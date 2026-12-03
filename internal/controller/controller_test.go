package controller_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	corefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"

	"github.com/lexfrei/ouroboros/internal/controller"
)

// captureLogs returns a slog.Logger that writes to a thread-safe bytes.Buffer
// at the given level, plus a getter that returns the accumulated text. Used
// to assert specific Debug / Warn lines fire from controller hot paths
// without coupling tests to handler internals.
func captureLogs(level slog.Level) (*slog.Logger, func() string) {
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)

	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &buf}, &slog.HandlerOptions{Level: level}))

	return logger, func() string {
		mu.Lock()
		defer mu.Unlock()

		return buf.String()
	}
}

// lockedWriter serialises Write calls so the slog text handler stays safe
// when invoked from informer event handlers and the reconcile worker on
// different goroutines.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()

	n, err := lw.w.Write(p)
	if err != nil {
		return n, errors.Wrap(err, "test buffer write")
	}

	return n, nil
}

const (
	syncTimeout   = 3 * time.Second
	exampleHost   = "foo.example.com"
	exampleGWHost = "gw.example.com"

	// Shared test fixtures across all *_test.go files in this package.
	// Hoisted so goconst stays quiet without rewriting each call site.
	testNamespaceDefault    = "default"
	testGatewayName         = "gw"
	testListenerHTTPS       = "https"
	testHostMatchingExample = "matching.example.com"
	testGatewayProxy        = "gw-proxy"
	testPlainListener       = "plain"
	testObjectName          = "test"
	testRouteKept           = "kept"
	testHostGRPC            = "grpc.example.com"
)

var (
	errSyntheticReconcile = errors.New("synthetic reconcile failure")
	errSyntheticDiscovery = errors.New("synthetic discovery failure")
)

type recordingReconciler struct {
	calls     atomic.Int32
	lastHosts atomic.Value
	failNext  atomic.Int32
}

func (r *recordingReconciler) Reconcile(_ context.Context, hosts []string) error {
	r.calls.Add(1)

	cloned := append([]string(nil), hosts...)
	r.lastHosts.Store(cloned)

	if r.failNext.Add(-1) >= 0 {
		return errSyntheticReconcile
	}

	return nil
}

func (r *recordingReconciler) Hosts() []string {
	v := r.lastHosts.Load()
	if v == nil {
		return nil
	}

	return v.([]string)
}

func waitFor(t *testing.T, deadline time.Duration, cond func() bool) {
	t.Helper()

	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("condition not met within %s", deadline)
}

func TestController_ReconcilesAfterIngressAdded(t *testing.T) {
	t.Parallel()

	ingress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: testObjectName, Namespace: testNamespaceDefault},
		Spec: networkingv1.IngressSpec{
			TLS: []networkingv1.IngressTLS{{Hosts: []string{exampleHost}}},
		},
	}

	coreClient := corefake.NewSimpleClientset(ingress)
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- ctrl.Run(ctx) }()

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == exampleHost
	})
}

func TestController_RetriesAfterReconcileFailure(t *testing.T) {
	t.Parallel()

	ingress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: testObjectName, Namespace: testNamespaceDefault},
		Spec: networkingv1.IngressSpec{
			TLS: []networkingv1.IngressTLS{{Hosts: []string{exampleHost}}},
		},
	}

	coreClient := corefake.NewSimpleClientset(ingress)
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}
	rec.failNext.Store(1)

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	waitFor(t, syncTimeout, func() bool { return rec.calls.Load() >= 2 })
}

func TestController_PicksUpGatewayAPIWhenEnabled(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: testNamespaceDefault},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(testObjectName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     testListenerHTTPS,
					Port:     443,
					Protocol: gatewayv1.HTTPSProtocolType,
					Hostname: gatewayHostnamePtr(exampleGWHost),
				},
			},
		},
	}

	coreClient := corefake.NewSimpleClientset()
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     true,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	// gateway-api fake.NewSimpleClientset(obj) does not seed its tracker with
	// pre-existing objects, so we Create after the controller has started.
	_, createErr := gwClient.GatewayV1().Gateways(testNamespaceDefault).Create(ctx, gateway, metav1.CreateOptions{})
	if createErr != nil {
		t.Fatalf("create gateway: %v", createErr)
	}

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == exampleGWHost
	})
}

func TestController_IgnoresGatewayAPIWhenDisabled(t *testing.T) {
	t.Parallel()

	coreClient := corefake.NewSimpleClientset()
	gwClient := gatewayfake.NewSimpleClientset()

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: testNamespaceDefault},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(testObjectName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     testListenerHTTPS,
					Port:     443,
					Protocol: gatewayv1.HTTPSProtocolType,
					Hostname: gatewayHostnamePtr(exampleGWHost),
				},
			},
		},
	}

	_, createErr := gwClient.GatewayV1().Gateways(testNamespaceDefault).Create(t.Context(), gateway, metav1.CreateOptions{})
	if createErr != nil {
		t.Fatalf("create gateway: %v", createErr)
	}

	rec := &recordingReconciler{}

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	// initial reconcile fires once at startup with no Ingress and no Gateway
	waitFor(t, syncTimeout, func() bool { return rec.calls.Load() >= 1 })

	if hosts := rec.Hosts(); len(hosts) != 0 {
		t.Errorf("expected no hosts when Gateway API is disabled, got %v", hosts)
	}
}

func TestController_StopsOnContextCancel(t *testing.T) {
	t.Parallel()

	coreClient := corefake.NewSimpleClientset()
	gwClient := gatewayfake.NewSimpleClientset()

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   func(_ context.Context, _ []string) error { return nil },
		ResyncPeriod: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)

	go func() { done <- ctrl.Run(ctx) }()

	time.Sleep(100 * time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(syncTimeout):
		t.Fatal("Run did not return after context cancel")
	}
}

func gatewayHostnamePtr(host string) *gatewayv1.Hostname {
	h := gatewayv1.Hostname(host)

	return &h
}

// TestController_AppliesIngressClassFilter pins the wiring of the
// IngressClass Option through the reconcile pipeline. A swap bug like
// FilterGateways(gateways, c.opts.IngressClass) would compile and pass
// the unit-level FilterIngresses tests, but this end-to-end check would
// catch it: the matching Ingress's hostname surfaces, the non-matching
// one does not.
func TestController_AppliesIngressClassFilter(t *testing.T) {
	t.Parallel()

	matchingClass := classNginxProxy
	skippedClass := "nginx-plain"

	matching := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "matching", Namespace: testNamespaceDefault},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &matchingClass,
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{testHostMatchingExample}}},
		},
	}
	skipped := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "skipped", Namespace: testNamespaceDefault},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &skippedClass,
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{"skipped.example.com"}}},
		},
	}

	coreClient := corefake.NewSimpleClientset(matching, skipped)
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
		IngressClass: matchingClass,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == testHostMatchingExample
	})
}

func TestDefaultResyncPeriod(t *testing.T) {
	t.Parallel()

	// Periodic resync is the controller's only recovery path when an Ingress
	// watch silently dies (kamaji-managed apiserver via konnectivity is one
	// reproducer where the initial watch establishes 200 OK but no events
	// flow afterwards). The default sets the worst-case event-to-reconcile
	// latency for those broken-watch setups; the chart and any out-of-tree
	// caller relying on the constant pin its expected upper bound here.
	const want = 30 * time.Second

	if controller.DefaultResyncPeriod != want {
		t.Fatalf("DefaultResyncPeriod: got %v, want %v", controller.DefaultResyncPeriod, want)
	}
}

func TestNew_NilOptionsDoesNotPanic(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("New(nil) must not panic, got: %v", r)
		}
	}()

	ctrl := controller.New(nil)
	if ctrl == nil {
		t.Fatal("New(nil) returned nil controller")
	}
}

func TestController_DebugLogsInformerAdd(t *testing.T) {
	t.Parallel()

	// Operators chasing kamaji-tenant watch latency flip controller.logLevel
	// to debug to surface AddFunc/UpdateFunc/DeleteFunc events. Pin the
	// promise: when the logger admits Debug records, an informer Add event
	// produces an "informer event" line tagged type=add and naming the
	// Ingress by namespace/name. A swap (e.g. AddFunc accidentally tagged
	// "update") would compile clean today; this test catches that.
	ingress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: testObjectName, Namespace: testNamespaceDefault},
		Spec: networkingv1.IngressSpec{
			TLS: []networkingv1.IngressTLS{{Hosts: []string{exampleHost}}},
		},
	}

	coreClient := corefake.NewSimpleClientset(ingress)
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}
	logger, captured := captureLogs(slog.LevelDebug)

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
		Logger:       logger,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	waitFor(t, syncTimeout, func() bool {
		out := captured()

		return strings.Contains(out, `level=DEBUG`) &&
			strings.Contains(out, `msg="informer event"`) &&
			strings.Contains(out, `type=add`) &&
			strings.Contains(out, testNamespaceDefault+"/"+testObjectName)
	})
}

func TestController_InfoLogsCacheSyncedElapsed(t *testing.T) {
	t.Parallel()

	// Cache-sync timing is the canonical Info-level observability for
	// initial startup latency. Pin that the line fires even with no
	// objects in the apiserver — the watch+sync still has to complete.
	coreClient := corefake.NewSimpleClientset()
	gwClient := gatewayfake.NewSimpleClientset()

	rec := &recordingReconciler{}
	logger, captured := captureLogs(slog.LevelInfo)

	ctrl := controller.New(&controller.Options{
		Core:         coreClient,
		Gateway:      gwClient,
		EnableGW:     false,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
		Logger:       logger,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = ctrl.Run(ctx) }()

	waitFor(t, syncTimeout, func() bool {
		out := captured()

		return strings.Contains(out, `level=INFO`) &&
			strings.Contains(out, `msg="informer cache synced"`) &&
			strings.Contains(out, "elapsed=")
	})
}

func TestNew_DoesNotMutateInputOptions(t *testing.T) {
	t.Parallel()

	// Callers may build a single Options struct in shared init code and
	// pass its pointer to multiple New() calls. If New defaults
	// ResyncPeriod by writing back through the pointer, the second call
	// inherits the first call's defaulted value and the contract becomes
	// stateful. Pin the immutability invariant.
	opts := controller.Options{}

	_ = controller.New(&opts)

	if opts.ResyncPeriod != 0 {
		t.Fatalf("New mutated opts.ResyncPeriod: got %v, want 0", opts.ResyncPeriod)
	}

	if opts.Logger != nil {
		t.Fatalf("New populated opts.Logger: got %v, want nil", opts.Logger)
	}
}

// serveGatewayAPIResources makes the fake discovery report the given
// gateway.networking.k8s.io/v1 resources as served.
func serveGatewayAPIResources(t *testing.T, client *gatewayfake.Clientset, resources ...string) {
	t.Helper()

	disc, ok := client.Discovery().(*fakediscovery.FakeDiscovery)
	if !ok {
		t.Fatalf("unexpected discovery type %T", client.Discovery())
	}

	list := &metav1.APIResourceList{GroupVersion: gatewayv1.GroupVersion.String()}
	for _, name := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: name, Namespaced: true})
	}

	disc.Resources = []*metav1.APIResourceList{list}
}

func grpcRouteOn(name, gatewayName, host string) *gatewayv1.GRPCRoute {
	return &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespaceDefault},
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(gatewayName)}},
			},
			Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(host)},
		},
	}
}

func startController(t *testing.T, opts *controller.Options) (context.Context, <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	done := make(chan error, 1)

	go func() { done <- controller.New(opts).Run(ctx) }()

	return ctx, done
}

func TestController_PicksUpGRPCRouteWhenServed(t *testing.T) {
	t.Parallel()

	gwClient := gatewayfake.NewSimpleClientset()
	serveGatewayAPIResources(t, gwClient, "gateways", "httproutes", "grpcroutes")

	rec := &recordingReconciler{}

	ctx, _ := startController(t, &controller.Options{
		Core:         corefake.NewSimpleClientset(),
		Gateway:      gwClient,
		EnableGW:     true,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
	})

	_, createErr := gwClient.GatewayV1().GRPCRoutes(testNamespaceDefault).
		Create(ctx, grpcRouteOn("grpc", testGatewayName, testHostGRPC), metav1.CreateOptions{})
	if createErr != nil {
		t.Fatalf("create grpcroute: %v", createErr)
	}

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == testHostGRPC
	})
}

// TestController_SkipsGRPCRouteWhenNotServed pins the upgrade path for
// clusters whose Gateway API CRDs predate GRPCRoute v1: the controller must
// keep serving Gateway/HTTPRoute hostnames instead of blocking forever on
// an informer for a resource the apiserver does not know.
func TestController_SkipsGRPCRouteWhenNotServed(t *testing.T) {
	t.Parallel()

	gwClient := gatewayfake.NewSimpleClientset()
	serveGatewayAPIResources(t, gwClient, "gateways", "httproutes")

	rec := &recordingReconciler{}
	logger, captured := captureLogs(slog.LevelInfo)

	ctx, _ := startController(t, &controller.Options{
		Core:         corefake.NewSimpleClientset(),
		Gateway:      gwClient,
		EnableGW:     true,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
		Logger:       logger,
	})

	_, grpcErr := gwClient.GatewayV1().GRPCRoutes(testNamespaceDefault).
		Create(ctx, grpcRouteOn("grpc", testGatewayName, testHostGRPC), metav1.CreateOptions{})
	if grpcErr != nil {
		t.Fatalf("create grpcroute: %v", grpcErr)
	}

	_, httpErr := gwClient.GatewayV1().HTTPRoutes(testNamespaceDefault).
		Create(ctx, httpRouteWithHostnames("rest", exampleHost), metav1.CreateOptions{})
	if httpErr != nil {
		t.Fatalf("create httproute: %v", httpErr)
	}

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == exampleHost
	})

	if out := captured(); !strings.Contains(out, "grpcroutes") || !strings.Contains(out, "level=WARN") {
		t.Errorf("expected a Warn naming grpcroutes when the resource is not served; got logs:\n%s", out)
	}
}

func TestController_FailsWhenGRPCRouteDiscoveryErrors(t *testing.T) {
	t.Parallel()

	gwClient := gatewayfake.NewSimpleClientset()
	gwClient.PrependReactor("get", "resource", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errSyntheticDiscovery
	})

	_, done := startController(t, &controller.Options{
		Core:         corefake.NewSimpleClientset(),
		Gateway:      gwClient,
		EnableGW:     true,
		Reconciler:   func(_ context.Context, _ []string) error { return nil },
		ResyncPeriod: time.Hour,
	})

	select {
	case err := <-done:
		if !errors.Is(err, errSyntheticDiscovery) {
			t.Fatalf("Run must surface the discovery error; got %v", err)
		}
	case <-time.After(syncTimeout):
		t.Fatal("Run did not fail on a discovery error")
	}
}

// TestController_AppliesGatewayClassFilterToGRPCRoutes pins the wiring of
// FilterGRPCRoutes: only the GRPCRoute attached to a Gateway of the
// configured class may surface.
func TestController_AppliesGatewayClassFilterToGRPCRoutes(t *testing.T) {
	t.Parallel()

	gwClient := gatewayfake.NewSimpleClientset()
	serveGatewayAPIResources(t, gwClient, "gateways", "httproutes", "grpcroutes")

	rec := &recordingReconciler{}

	ctx, _ := startController(t, &controller.Options{
		Core:         corefake.NewSimpleClientset(),
		Gateway:      gwClient,
		EnableGW:     true,
		Reconciler:   rec.Reconcile,
		ResyncPeriod: time.Hour,
		GatewayClass: classEnvoyProxy,
	})

	objects := []struct {
		gateway *gatewayv1.Gateway
		route   *gatewayv1.GRPCRoute
	}{
		{gatewayWithClass("gw-plain", "envoy-plain"), grpcRouteOn("skipped", "gw-plain", "skipped.example.com")},
		{gatewayWithClass(testGatewayProxy, classEnvoyProxy), grpcRouteOn(testRouteKept, testGatewayProxy, testHostGRPC)},
	}

	for _, obj := range objects {
		_, gwErr := gwClient.GatewayV1().Gateways(testNamespaceDefault).Create(ctx, obj.gateway, metav1.CreateOptions{})
		if gwErr != nil {
			t.Fatalf("create gateway: %v", gwErr)
		}

		_, rtErr := gwClient.GatewayV1().GRPCRoutes(testNamespaceDefault).Create(ctx, obj.route, metav1.CreateOptions{})
		if rtErr != nil {
			t.Fatalf("create grpcroute: %v", rtErr)
		}
	}

	waitFor(t, syncTimeout, func() bool {
		hosts := rec.Hosts()

		return len(hosts) == 1 && hosts[0] == testHostGRPC
	})
}
