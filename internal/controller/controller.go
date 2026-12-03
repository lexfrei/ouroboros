package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/errors"
	"golang.org/x/sync/errgroup"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"
)

// DefaultResyncPeriod is the SharedInformerFactory resync period applied when
// Options.ResyncPeriod is zero. Periodic resync is the controller's only
// recovery path for an Ingress watch that silently dies — observed on
// kamaji-managed tenant kube-apiservers reached through konnectivity, where
// the initial watch returns 200 OK but no events ever flow afterwards. The
// default doubles as the worst-case event-to-reconcile latency for those
// broken-watch setups, so it is exported and pinned via TestDefaultResyncPeriod
// to keep the chart's resync default and any out-of-tree caller in lock-step.
const DefaultResyncPeriod = 30 * time.Second

const (
	queueKey  = "reconcile"
	queueName = "ouroboros"

	grpcRoutesResource = "grpcroutes"
)

// ReconcileFunc applies a desired hostname set somewhere (CoreDNS ConfigMap,
// /etc/hosts file, etc.). It is called from a single worker goroutine, so the
// implementation does not need to be reentrant.
type ReconcileFunc func(ctx context.Context, hosts []string) error

// Options bundles Controller dependencies.
type Options struct {
	Core         kubernetes.Interface
	Gateway      gatewayclient.Interface
	EnableGW     bool
	Reconciler   ReconcileFunc
	ResyncPeriod time.Duration
	Logger       *slog.Logger

	// IngressClass, when non-empty, restricts hostname extraction to
	// Ingresses whose spec.ingressClassName matches it. Ingresses without an
	// explicit class are dropped under the filter — see FilterIngresses for
	// the rationale (hairpin-proxy upstream issue #17: multiple
	// ingress-controllers with different PROXY-protocol settings).
	IngressClass string

	// GatewayClass, when non-empty, restricts hostname extraction to
	// Gateways whose spec.gatewayClassName matches it, and to HTTPRoutes and
	// GRPCRoutes attached (via parentRefs) to one of the surviving Gateways.
	GatewayClass string
}

// Controller watches Ingress resources (and optionally Gateway, HTTPRoute and
// GRPCRoute) and
// fans every event into a single rate-limited workqueue key so reconcile
// calls coalesce naturally.
type Controller struct {
	opts Options
	log  *slog.Logger
}

// New builds a Controller. Logger == nil silences output. The supplied
// Options pointer is NOT mutated — defaulting happens on the local copy
// so callers can safely reuse the struct (e.g. in tests). A nil opts
// pointer is treated as an empty Options{} rather than panicking — keeps
// callers safe during early bootstrap where Options may be assembled
// piece-meal.
func New(opts *Options) *Controller {
	var local Options
	if opts != nil {
		local = *opts
	}

	if local.ResyncPeriod == 0 {
		local.ResyncPeriod = DefaultResyncPeriod
	}

	logger := local.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Controller{opts: local, log: logger}
}

// Run starts informers and the reconcile worker. It blocks until ctx is
// canceled or a fatal error occurs. Returns nil on clean shutdown.
func (c *Controller) Run(ctx context.Context) error {
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: queueName},
	)

	handler := cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			c.log.Debug("informer event", "type", "add", "obj", describeObj(obj))
			queue.Add(queueKey)
		},
		UpdateFunc: func(_, obj any) {
			c.log.Debug("informer event", "type", "update", "obj", describeObj(obj))
			queue.Add(queueKey)
		},
		DeleteFunc: func(obj any) {
			c.log.Debug("informer event", "type", "delete", "obj", describeObj(obj))
			queue.Add(queueKey)
		},
	}

	coreFactory, state, regErr := c.registerCoreInformer(handler)
	if regErr != nil {
		return regErr
	}

	gatewayFactory, gwErr := c.registerGatewayInformers(ctx, handler, &state)
	if gwErr != nil {
		return gwErr
	}

	coreFactory.Start(ctx.Done())

	if gatewayFactory != nil {
		gatewayFactory.Start(ctx.Done())
	}

	syncStart := time.Now()

	syncErr := waitForSync(ctx, coreFactory, gatewayFactory)
	if syncErr != nil {
		return syncErr
	}

	c.log.Info("informer cache synced", "elapsed", time.Since(syncStart))

	queue.Add(queueKey)

	return c.runWorkers(ctx, queue, &state)
}

// describeObj renders a `<go-type> <namespace>/<name>` string for logging
// informer events. Tombstones (cache.DeletedFinalStateUnknown, delivered
// when a watch deletion event was missed during a disconnect) are unwrapped
// so the line still names the object whose deletion the controller reacted
// to instead of just "tombstone of unknown" — that's the exact case where
// keeping identity in the log matters for diagnosis. Falls back to the bare
// type when obj implements neither metav1.Object nor the tombstone shape.
func describeObj(obj any) string {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		return "tombstone(" + tomb.Key + ") " + describeObj(tomb.Obj)
	}

	if accessor, ok := obj.(metav1.Object); ok {
		return fmt.Sprintf("%T %s/%s", obj, accessor.GetNamespace(), accessor.GetName())
	}

	return fmt.Sprintf("%T", obj)
}

func (c *Controller) registerCoreInformer(handler cache.ResourceEventHandler) (informers.SharedInformerFactory, listerState, error) {
	factory := informers.NewSharedInformerFactory(c.opts.Core, c.opts.ResyncPeriod)
	state := listerState{ingress: factory.Networking().V1().Ingresses().Lister()}

	err := c.registerInformer(factory.Networking().V1().Ingresses().Informer(), handler, "Ingress")
	if err != nil {
		return nil, listerState{}, err
	}

	return factory, state, nil
}

// registerInformer attaches the shared event handler and the Warn-logging
// watch error handler to one informer.
func (c *Controller) registerInformer(informer cache.SharedIndexInformer, handler cache.ResourceEventHandler, kind string) error {
	_, err := informer.AddEventHandler(handler)
	if err != nil {
		return errors.Wrapf(err, "register %s handler", kind)
	}

	err = informer.SetWatchErrorHandler(c.watchErrorHandler(kind))
	if err != nil {
		return errors.Wrapf(err, "set %s watch error handler", kind)
	}

	return nil
}

// watchErrorHandler returns a cache.WatchErrorHandler that surfaces every
// ListAndWatch failure as a Warn log line tagged with the watched kind.
// Critical for diagnosing setups where a watch silently dies after the
// initial healthy connection (kamaji-managed tenant kube-apiservers reached
// through konnectivity have shown this pattern in cozystack e2e) — the
// default client-go handler logs at varying levels and is easy to miss
// in pod logs scoped to the controller's own slog handler.
func (c *Controller) watchErrorHandler(kind string) cache.WatchErrorHandler {
	return func(_ *cache.Reflector, err error) {
		c.log.Warn("watch error", "kind", kind, "error", err)
	}
}

func (c *Controller) registerGatewayInformers(
	ctx context.Context,
	handler cache.ResourceEventHandler,
	state *listerState,
) (gatewayinformers.SharedInformerFactory, error) {
	if !c.opts.EnableGW || c.opts.Gateway == nil {
		return nil, nil //nolint:nilnil // gateway-api disabled is a valid configuration
	}

	factory := gatewayinformers.NewSharedInformerFactory(c.opts.Gateway, c.opts.ResyncPeriod)
	gatewayV1 := factory.Gateway().V1()

	state.gateway = gatewayV1.Gateways().Lister()

	err := c.registerInformer(gatewayV1.Gateways().Informer(), handler, "Gateway")
	if err != nil {
		return nil, err
	}

	state.route = gatewayV1.HTTPRoutes().Lister()

	err = c.registerInformer(gatewayV1.HTTPRoutes().Informer(), handler, "HTTPRoute")
	if err != nil {
		return nil, err
	}

	served, err := c.grpcRoutesServed(ctx)
	if err != nil {
		return nil, err
	}

	if !served {
		return factory, nil
	}

	state.grpcRoute = gatewayV1.GRPCRoutes().Lister()

	err = c.registerInformer(gatewayV1.GRPCRoutes().Informer(), handler, "GRPCRoute")
	if err != nil {
		return nil, err
	}

	return factory, nil
}

// grpcRoutesServed reports whether the apiserver serves GRPCRoute v1.
// Clusters running Gateway API CRDs older than v1.1 lack it, and an informer
// for an unserved resource would block the cache sync forever, taking
// Ingress and HTTPRoute hairpinning down with it.
func (c *Controller) grpcRoutesServed(ctx context.Context) (bool, error) {
	groupVersion := gatewayv1.GroupVersion.String()

	list, err := c.opts.Gateway.Discovery().ServerResourcesForGroupVersionWithContext(ctx, groupVersion)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, errors.Wrapf(err, "discover %s resources", groupVersion)
	}

	if list != nil {
		for index := range list.APIResources {
			if list.APIResources[index].Name == grpcRoutesResource {
				return true, nil
			}
		}
	}

	c.log.Warn("GRPCRoute is not served by the apiserver; its hostnames are ignored until the controller restarts",
		"resource", grpcRoutesResource,
		"groupVersion", groupVersion)

	return false, nil
}

func (c *Controller) runWorkers(
	ctx context.Context,
	queue workqueue.TypedRateLimitingInterface[string],
	state *listerState,
) error {
	group, gctx := errgroup.WithContext(ctx)

	group.Go(func() error {
		<-gctx.Done()

		queue.ShutDown()

		return nil
	})

	group.Go(func() error {
		c.worker(gctx, queue, state)

		return nil
	})

	groupErr := group.Wait()
	if groupErr != nil && !errors.Is(groupErr, context.Canceled) {
		return errors.Wrap(groupErr, "controller run")
	}

	return nil
}

func (c *Controller) worker(
	ctx context.Context,
	queue workqueue.TypedRateLimitingInterface[string],
	state *listerState,
) {
	for {
		key, shutdown := queue.Get()
		if shutdown {
			return
		}

		err := c.reconcileOnce(ctx, state)
		if err != nil {
			c.log.Error("reconcile failed", "error", err)
			queue.AddRateLimited(key)
		} else {
			queue.Forget(key)
		}

		queue.Done(key)
	}
}

func (c *Controller) reconcileOnce(ctx context.Context, state *listerState) error {
	objs, listErr := listAll(state)
	if listErr != nil {
		return listErr
	}

	c.log.Debug("reconcile starting",
		"ingressesSeen", len(objs.ingresses),
		"gatewaysSeen", len(objs.gateways),
		"routesSeen", len(objs.routes),
		"grpcRoutesSeen", len(objs.grpcRoutes))

	ingresses := FilterIngresses(objs.ingresses, c.opts.IngressClass)
	gateways := FilterGateways(objs.gateways, c.opts.GatewayClass)

	// Always go through the route filters so the public API has one
	// reachable contract. When no GatewayClass filter is set, pass nil
	// survivors and the functions pass-through every non-nil route —
	// preserves v0.1/v0.2 behaviour for clusters with a single class
	// without leaving an untested branch in the package.
	var survivors []*gatewayv1.Gateway
	if c.opts.GatewayClass != "" {
		survivors = gateways
	}

	routes := FilterHTTPRoutes(objs.routes, survivors)
	grpcRoutes := FilterGRPCRoutes(objs.grpcRoutes, survivors)

	hosts := ExtractHostnames(ingresses, gateways, routes, grpcRoutes)

	c.log.Debug("reconcile applying", "hosts", len(hosts))

	reconcileErr := c.opts.Reconciler(ctx, hosts)
	if reconcileErr != nil {
		return errors.Wrap(reconcileErr, "apply reconcile")
	}

	return nil
}

// listedObjects holds the raw, unfiltered lister output for one reconcile.
type listedObjects struct {
	ingresses  []*networkingv1.Ingress
	gateways   []*gatewayv1.Gateway
	routes     []*gatewayv1.HTTPRoute
	grpcRoutes []*gatewayv1.GRPCRoute
}

// listAll fans out List() across the lister kinds the controller watches.
// Hoisted out of reconcileOnce so the latter stays inside funlen's ceiling
// and the per-resource error handling lives in one place.
func listAll(state *listerState) (listedObjects, error) {
	var (
		objs listedObjects
		err  error
	)

	objs.ingresses, err = state.ingress.List(labels.Everything())
	if err != nil {
		return listedObjects{}, errors.Wrap(err, "list ingresses")
	}

	if state.gateway != nil {
		objs.gateways, err = state.gateway.List(labels.Everything())
		if err != nil {
			return listedObjects{}, errors.Wrap(err, "list gateways")
		}
	}

	if state.route != nil {
		objs.routes, err = state.route.List(labels.Everything())
		if err != nil {
			return listedObjects{}, errors.Wrap(err, "list httproutes")
		}
	}

	if state.grpcRoute != nil {
		objs.grpcRoutes, err = state.grpcRoute.List(labels.Everything())
		if err != nil {
			return listedObjects{}, errors.Wrap(err, "list grpcroutes")
		}
	}

	return objs, nil
}

func waitForSync(
	ctx context.Context,
	core informers.SharedInformerFactory,
	gateway gatewayinformers.SharedInformerFactory,
) error {
	coreSynced := core.WaitForCacheSync(ctx.Done())
	for resource, ok := range coreSynced {
		if !ok {
			return errors.Errorf("core informer %s did not sync", resource)
		}
	}

	if gateway == nil {
		return nil
	}

	gwSynced := gateway.WaitForCacheSync(ctx.Done())
	for resource, ok := range gwSynced {
		if !ok {
			return errors.Errorf("gateway informer %s did not sync", resource)
		}
	}

	return nil
}
