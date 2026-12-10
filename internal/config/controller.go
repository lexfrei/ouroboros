package config

import (
	"flag"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
)

// Reserved annotation keys that ouroboros refuses to accept through the
// operator passthrough. ouroboros.lexfrei.tech/source is set internally;
// external-dns.alpha.kubernetes.io/target would override the proxy
// ClusterIP target ouroboros emits, defeating the purpose of the chart.
//
//nolint:gochecknoglobals // immutable, package-private allow-list.
var reservedAnnotationKeys = []string{
	"ouroboros.lexfrei.tech/source",
	"external-dns.alpha.kubernetes.io/target",
}

// Reserved label keys that ouroboros owns. managed-by is the chart-wide
// ownership marker; instance scopes prune to a single release.
//
//nolint:gochecknoglobals // immutable, package-private allow-list.
var reservedLabelKeys = []string{
	"app.kubernetes.io/managed-by",
	"ouroboros.lexfrei.tech/instance",
}

// Mode selects which reconciler the controller uses.
type Mode string

const (
	// ModeCoreDNS rewrites kube-system/coredns ConfigMap.
	ModeCoreDNS Mode = "coredns"

	// ModeEtcHosts writes to a host-mounted /etc/hosts file (DaemonSet mode).
	ModeEtcHosts Mode = "etc-hosts"

	// ModeExternalDNS emits externaldns.k8s.io/v1alpha1.DNSEndpoint CRs.
	ModeExternalDNS Mode = "external-dns"

	// ModeCorednsImport writes plugin-only "rewrite name" snippets into a
	// separate ConfigMap that the CoreDNS Corefile's `import` directive
	// pulls in at runtime. Unlike ModeCoreDNS, this mode does not touch
	// the main kube-system/coredns Corefile, which keeps the controller
	// out of contention with whatever Helm/Kustomize/Flux owner re-renders
	// that Corefile from values. The target ConfigMap is normally
	// kube-system/coredns-custom (so it's mounted by the same Deployment
	// that runs CoreDNS) and the chart's `import /etc/coredns/custom/*.override`
	// glob picks up the data key as a Corefile snippet.
	ModeCorednsImport Mode = "coredns-import"
)

// SupportedModes is the canonical list of reconcile modes. The --mode flag's
// Usage string is built from this slice so adding a new Mode constant here
// automatically updates `ouroboros controller --help` (and the help-text
// pin-down test catches anyone who introduces a Mode constant without
// adding it to this list).
//
//nolint:gochecknoglobals // immutable enum list, package-private to config.
var SupportedModes = []Mode{
	ModeCoreDNS,
	ModeCorednsImport,
	ModeEtcHosts,
	ModeExternalDNS,
}

// ModeFlagUsage returns the help text rendered by `ouroboros controller
// --help` for the --mode flag. Built from SupportedModes so the help text
// cannot drift away from the actual enum.
func ModeFlagUsage() string {
	quoted := make([]string, len(SupportedModes))
	for i, mode := range SupportedModes {
		quoted[i] = `"` + string(mode) + `"`
	}

	return "reconcile mode (one of " + strings.Join(quoted, ", ") + ")"
}

// NeedsCorednsRewriteCheck reports whether this mode mutates what CoreDNS
// resolves (directly or via the `import` directive), and therefore needs
// the node-local-dns startup probe — node-local-dns forwards non-
// cluster.local queries upstream, bypassing any rewrite block we install,
// and the resulting hairpin failure has no other surfacing. Modes that
// don't touch CoreDNS resolution (etc-hosts, external-dns) skip the probe.
func (m Mode) NeedsCorednsRewriteCheck() bool {
	return m == ModeCoreDNS || m == ModeCorednsImport
}

// ControllerConfig is the runtime configuration for `ouroboros controller`.
type ControllerConfig struct {
	Mode             Mode
	KubeConfig       string
	EnableGatewayAPI bool
	ResyncPeriod     time.Duration

	// LogLevel selects the slog handler verbosity ("debug", "info", "warn",
	// "error"). Empty default normalises to "info" via DefaultController.
	// Validate parses the value through slog.Level.UnmarshalText so a typo
	// fails fast at startup rather than silently downgrading verbosity —
	// the diagnostic path operators reach for under CI flakes shouldn't
	// hide behind a soft default.
	LogLevel string

	// resolvedLogLevel caches the parsed slog level after Validate succeeds
	// so runController can wire the logger without a second parse — and so
	// a future refactor that moves SlogLevel out of validateCommon cannot
	// silently break the assumption that the second call is infallible.
	resolvedLogLevel slog.Level
	logLevelResolved bool

	// ClusterDomain is the kubelet --cluster-domain in effect. Empty at
	// flag-parse time triggers auto-detection from /etc/resolv.conf;
	// callers override via --cluster-domain or
	// OUROBOROS_CONTROLLER_CLUSTER_DOMAIN. Non-default clusters
	// (cozystack tenants with `cozy.local`, RKE2 with custom domain,
	// federations with `k8s.example.com`) MUST set this, because the
	// chart-derived ProxyFQDN suffix has to match what kube-dns
	// actually serves.
	ClusterDomain string

	CorednsNamespace string
	CorednsConfigMap string
	CorednsKey       string

	// ProxyFQDN is the explicit, fully-qualified rewrite-target FQDN
	// (e.g. "ouroboros-proxy.cozy-ouroboros.svc.cozy.local."). When
	// non-empty, ResolveProxyFQDN returns it unchanged — the explicit
	// override path. When empty, ResolveProxyFQDN composes the FQDN from
	// ProxyServiceName + ProxyServiceNamespace + ClusterDomain at
	// runtime, which lets the chart stay platform-agnostic (no need to
	// know cluster-domain at template time; auto-detect handles it).
	ProxyFQDN string

	// ProxyServiceName + ProxyServiceNamespace identify the in-cluster
	// Service the controller writes rewrites against. Used by
	// ResolveProxyFQDN to compose ProxyFQDN at runtime when the explicit
	// flag was not passed. Charts that omit --proxy-fqdn MUST pass these
	// two together with --cluster-domain (or rely on auto-detect of the
	// latter).
	ProxyServiceName      string
	ProxyServiceNamespace string

	// CorednsImport* fields apply when Mode == ModeCorednsImport. They
	// describe the *separate* ConfigMap that the CoreDNS Corefile's
	// `import` directive pulls in. Defaults render ouroboros-owned
	// `rewrite name` lines into kube-system/coredns-custom under the
	// `ouroboros.override` key — the `.override` extension matches the
	// glob the chart configures CoreDNS to import.
	CorednsImportNamespace string
	CorednsImportConfigMap string
	CorednsImportKey       string

	EtcHostsPath string
	ProxyIP      string

	// IngressClass scopes hostname extraction to Ingresses whose
	// spec.ingressClassName matches it. Empty disables the filter.
	IngressClass string
	// GatewayClass scopes hostname extraction to Gateways whose
	// spec.gatewayClassName matches it (and HTTPRoutes / GRPCRoutes attached
	// to them).
	GatewayClass string

	// ExternalDNS* fields apply when Mode == ModeExternalDNS.
	ExternalDNSNamespace    string
	ExternalDNSRecordTTL    int64
	ExternalDNSProxyIP      string
	ExternalDNSProxyService string
	ExternalDNSAnnotations  map[string]string
	// ExternalDNSLabels are arbitrary metadata.labels copied verbatim onto
	// every emitted DNSEndpoint. Use case: multi-instance external-dns
	// deployments that filter their CRD source via --label-filter (e.g.
	// 'external-dns-instance=internal-dns' so ouroboros's hairpin records
	// route to the internal-zone controller while a separate instance
	// handles public DNS).
	ExternalDNSLabels map[string]string

	// ExternalDNSOutput selects the object kind ouroboros emits in
	// external-dns mode: 'crd' (default) emits DNSEndpoint CRs;
	// 'service' emits annotated headless Services. Service-mode
	// integrates with external-dns instances configured with
	// --source=service and --annotation-prefix (split-horizon DNS).
	ExternalDNSOutput ExternalDNSOutput

	// ExternalDNSAnnotationPrefix is the annotation key prefix
	// (including the trailing '/') under which Service-mode renders
	// hostname/target/ttl. Default is the upstream external-dns alpha
	// prefix; operators running a dedicated internal-zone external-dns
	// instance with a custom prefix override here.
	ExternalDNSAnnotationPrefix string
}

// ExternalDNSOutput is the enum of supported external-dns output kinds.
type ExternalDNSOutput string

const (
	// OutputCRD emits externaldns.k8s.io/v1alpha1.DNSEndpoint CRs. The
	// receiving external-dns instance must include 'crd' in its
	// --source list.
	OutputCRD ExternalDNSOutput = "crd"
	// OutputService emits annotated headless Services. The receiving
	// external-dns instance must include 'service' in its --source list
	// and the configured --annotation-prefix must match
	// ExternalDNSAnnotationPrefix.
	OutputService ExternalDNSOutput = "service"
)

const (
	// defaultExternalDNSAnnotationPrefix is the upstream alpha prefix
	// every external-dns instance reads by default. Service-mode
	// outputs render under this unless the operator overrides for
	// split-horizon scenarios.
	defaultExternalDNSAnnotationPrefix = "external-dns.alpha.kubernetes.io/"

	defaultExternalDNSRecordTTL int64 = 60
	// maxExternalDNSPassthrough caps both the annotation map and the
	// label map at the same chart-level safety bound. The metadata.name
	// length isn't the constraint here — sheer entry count is, to keep
	// rendered Deployment args manageable.
	maxExternalDNSPassthrough       = 32
	maxRecordTTLSeconds       int64 = 86400
	maxDNS1123LabelLen              = 63

	// defaultCoreDNSNamespace is the kubelet/CoreDNS conventional namespace.
	// Used as the default for both ModeCoreDNS (live Corefile mutation) and
	// ModeCorednsImport (separate ConfigMap the Corefile imports).
	defaultCoreDNSNamespace = "kube-system"

	// defaultProxyServiceName is the conventional in-cluster Service name
	// for the ouroboros-proxy. Used both as the chart's release-default
	// proxy-service-name AND as the externaldns-mode proxy-service hint —
	// hoisted to a single source of truth so the chart, the externaldns
	// output, and the runtime composer all agree on the literal.
	defaultProxyServiceName = "ouroboros-proxy"
)

// DefaultController returns the safe defaults.
func DefaultController() ControllerConfig {
	const defaultResync = 10 * time.Minute

	return ControllerConfig{
		Mode:                        ModeCoreDNS,
		ResyncPeriod:                defaultResync,
		LogLevel:                    "info",
		ExternalDNSOutput:           OutputCRD,
		ExternalDNSAnnotationPrefix: defaultExternalDNSAnnotationPrefix,
		CorednsNamespace:            defaultCoreDNSNamespace,
		CorednsConfigMap:            "coredns",
		CorednsKey:                  "Corefile",
		// ProxyFQDN deliberately empty by default — a non-empty seed
		// would short-circuit ResolveProxyFQDN and silently shadow the
		// chart-supplied --proxy-service-name + --proxy-service-namespace
		// flags, defeating the runtime-composition path that makes the
		// chart platform-agnostic. Operators/charts that want a baked
		// FQDN pass --proxy-fqdn explicitly.
		ProxyFQDN:        "",
		ProxyServiceName: defaultProxyServiceName,
		// ProxyServiceNamespace deliberately empty — release namespace is
		// chart-derived. Chart passes --proxy-service-namespace explicitly;
		// bare-binary deployments must set OUROBOROS_CONTROLLER_PROXY_SERVICE_NAMESPACE
		// or pass --proxy-service-namespace.
		CorednsImportNamespace:  defaultCoreDNSNamespace,
		CorednsImportConfigMap:  "coredns-custom",
		CorednsImportKey:        "ouroboros.override",
		EtcHostsPath:            "/host/etc/hosts",
		ExternalDNSRecordTTL:    defaultExternalDNSRecordTTL,
		ExternalDNSProxyService: defaultProxyServiceName,
	}
}

// ResolveProxyFQDN returns the rewrite-target FQDN to write into CoreDNS
// rewrites: either the explicit ProxyFQDN if set, or composed from
// ProxyServiceName + ProxyServiceNamespace + ClusterDomain at runtime.
//
// Composition is the platform-agnostic path: a chart that does not know
// the cluster's DNS domain at template time can omit --proxy-fqdn,
// pass --proxy-service-name + --proxy-service-namespace, and rely on
// the controller's auto-detect of cluster-domain (from /etc/resolv.conf)
// to fill in the suffix at startup. Charts that DO know the domain
// (operator-supplied controller.clusterDomain) keep using the explicit
// --proxy-fqdn path; ResolveProxyFQDN returns that value unchanged.
//
// When composing, a trailing dot on ClusterDomain is normalised away so
// the result has exactly one trailing dot (CoreDNS rewrite name targets
// must be FQDN with a single trailing dot).
func (c *ControllerConfig) ResolveProxyFQDN() (string, error) {
	if c.ProxyFQDN != "" {
		return c.ProxyFQDN, nil
	}

	if c.ProxyServiceName == "" {
		return "", errors.New(
			"resolve proxy-fqdn: --proxy-fqdn empty and --proxy-service-name empty " +
				"(set one explicitly OR pass --proxy-service-name + --proxy-service-namespace)",
		)
	}

	if c.ProxyServiceNamespace == "" {
		return "", errors.New(
			"resolve proxy-fqdn: --proxy-fqdn empty and --proxy-service-namespace empty " +
				"(chart must set --proxy-service-namespace, typically .Release.Namespace)",
		)
	}

	if c.ClusterDomain == "" {
		return "", errors.New(
			"resolve proxy-fqdn: --proxy-fqdn empty and --cluster-domain empty " +
				"(auto-detect must populate cluster-domain before ResolveProxyFQDN runs)",
		)
	}

	domain := strings.TrimSuffix(c.ClusterDomain, ".")

	return c.ProxyServiceName + "." + c.ProxyServiceNamespace + ".svc." + domain + ".", nil
}

// SlogLevel parses LogLevel through slog.Level.UnmarshalText. Returns the
// resolved level on success and a wrapped error otherwise; main.go uses this
// to construct the logger after ParseControllerFlags succeeds. The first
// successful call caches its result so subsequent reads (typically from
// runController after Validate) are infallible by construction even if a
// future refactor changes where Validate calls this.
func (c *ControllerConfig) SlogLevel() (slog.Level, error) {
	if c.logLevelResolved {
		return c.resolvedLogLevel, nil
	}

	var level slog.Level

	parseErr := level.UnmarshalText([]byte(c.LogLevel))
	if parseErr != nil {
		return 0, errors.Wrapf(parseErr, "parse log-level %q", c.LogLevel)
	}

	c.resolvedLogLevel = level
	c.logLevelResolved = true

	return level, nil
}

// Validate enforces invariants that ParseControllerFlags cannot express
// declaratively.
func (c *ControllerConfig) Validate() error {
	commonErr := c.validateCommon()
	if commonErr != nil {
		return commonErr
	}

	// For modes that consume ProxyFQDN, resolve it now (either explicit
	// --proxy-fqdn or compose from --proxy-service-name + --proxy-service-namespace
	// + --cluster-domain). Mutates c.ProxyFQDN so downstream code reads
	// the resolved value. Done inside Validate so a runtime-composition
	// shape passes the same gate as an explicit --proxy-fqdn — if neither
	// path is satisfied, ResolveProxyFQDN returns a precise error and
	// Validate forwards it.
	if c.Mode.NeedsCorednsRewriteCheck() {
		resolved, err := c.ResolveProxyFQDN()
		if err != nil {
			return errors.Wrap(err, "validate")
		}

		c.ProxyFQDN = resolved
	}

	switch c.Mode {
	case ModeCoreDNS:
		return c.validateCoreDNSMode()
	case ModeEtcHosts:
		return c.validateEtcHostsMode()
	case ModeExternalDNS:
		return c.validateExternalDNSMode()
	case ModeCorednsImport:
		return c.validateCorednsImportMode()
	default:
		return errors.Errorf("unknown mode %q", c.Mode)
	}
}

// validateCommon checks invariants that hold across all modes: gateway-class
// without --gateway-api is a silent no-op trap; --log-level typos must fail
// fast rather than downgrade to info. Hoisted out of Validate so the per-mode
// switch stays under cyclop's complexity ceiling.
func (c *ControllerConfig) validateCommon() error {
	if c.GatewayClass != "" && !c.EnableGatewayAPI {
		return errors.New(
			"gateway-class is set but gateway-api is disabled — the filter is a no-op without --gateway-api; " +
				"either enable Gateway-API watching or remove the gateway-class flag")
	}

	_, levelErr := c.SlogLevel()
	if levelErr != nil {
		return errors.Wrap(levelErr, "validate")
	}

	return nil
}

func (c *ControllerConfig) validateCoreDNSMode() error {
	// ProxyFQDN already resolved by Validate (see runtime-composition path
	// above). Empty here means resolution returned empty without error,
	// which only happens when the operator explicitly opted out of
	// rewrites — ill-defined for coredns mode.
	if c.ProxyFQDN == "" {
		return errors.New("proxy-fqdn is required for coredns mode (resolution returned empty)")
	}

	if !strings.HasSuffix(c.ProxyFQDN, ".") {
		return errors.Errorf(
			"proxy-fqdn %q must end with a trailing dot (CoreDNS rewrite name targets are FQDN)",
			c.ProxyFQDN,
		)
	}

	if c.CorednsNamespace == "" || c.CorednsConfigMap == "" || c.CorednsKey == "" {
		return errors.New("coredns namespace, configmap and key must be non-empty")
	}

	return nil
}

func (c *ControllerConfig) validateCorednsImportMode() error {
	if c.ProxyFQDN == "" {
		return errors.New("proxy-fqdn is required for coredns-import mode (resolution returned empty)")
	}

	if !strings.HasSuffix(c.ProxyFQDN, ".") {
		return errors.Errorf(
			"proxy-fqdn %q must end with a trailing dot (CoreDNS rewrite name targets are FQDN)",
			c.ProxyFQDN,
		)
	}

	if c.CorednsImportNamespace == "" || c.CorednsImportConfigMap == "" || c.CorednsImportKey == "" {
		return errors.New("coredns-import namespace, configmap and key must be non-empty")
	}

	return nil
}

func (c *ControllerConfig) validateEtcHostsMode() error {
	if c.EtcHostsPath == "" {
		return errors.New("etc-hosts path is required for etc-hosts mode")
	}

	if c.ProxyIP == "" {
		return errors.New("proxy-ip is required for etc-hosts mode")
	}

	return nil
}

var (
	// dns1123LabelRE matches lowercase RFC 1123 labels — the constraint
	// Kubernetes namespaces must satisfy.
	dns1123LabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	// annotationKeyRE matches the valid character set for Kubernetes
	// annotation keys. Single-segment legacy keys are accepted; we do not
	// require the prefix/name split here.
	annotationKeyRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9./_-]*$`)

	// labelNameRE matches the "name" part of a Kubernetes label key
	// (RFC 1123 label-style: alphanumeric with optional dashes /
	// underscores / dots in the middle, ≤63 chars enforced separately).
	// Stricter than annotationKeyRE because the apiserver applies
	// stricter rules to label-keys; catching it locally avoids the
	// delete-all-on-bad-input failure mode.
	labelNameRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

	// labelPrefixRE matches the "prefix" part of a Kubernetes label key
	// (DNS-1123 subdomain: lowercase alphanumeric, dashes between
	// segments, segments separated by dots; ≤253 chars enforced
	// separately). Strictly tighter than annotationKeyRE — uppercase
	// and underscores are NOT allowed in a label-key prefix even though
	// annotation-key prefixes accept them. Apiserver enforces this and
	// rejects mismatched keys with a confusing error; catching locally
	// keeps the controller out of the delete-all defence layer.
	labelPrefixRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

func (c *ControllerConfig) validateExternalDNSMode() error {
	outputErr := c.validateExternalDNSOutput()
	if outputErr != nil {
		return outputErr
	}

	targetErr := c.validateExternalDNSTarget()
	if targetErr != nil {
		return targetErr
	}

	scalarErr := c.validateExternalDNSScalars()
	if scalarErr != nil {
		return scalarErr
	}

	if len(c.ExternalDNSAnnotations) > maxExternalDNSPassthrough {
		return errors.Errorf(
			"external-dns-annotation: %d entries exceeds the safety bound of %d",
			len(c.ExternalDNSAnnotations), maxExternalDNSPassthrough)
	}

	annoErr := validateAnnotationKeys(c.ExternalDNSAnnotations)
	if annoErr != nil {
		return annoErr
	}

	return validateLabelKeys(c.ExternalDNSLabels)
}

func validateLabelKeys(labels map[string]string) error {
	if len(labels) > maxExternalDNSPassthrough {
		return errors.Errorf(
			"external-dns-label: %d entries exceeds the safety bound of %d",
			len(labels), maxExternalDNSPassthrough)
	}

	for key := range labels {
		validateErr := validateLabelKey(key)
		if validateErr != nil {
			return validateErr
		}

		if slices.Contains(reservedLabelKeys, key) {
			return errors.Errorf(
				"external-dns-label key %q is owned by ouroboros for ownership/prune scoping — pick a different key",
				key)
		}
	}

	return nil
}

// validateLabelKey enforces the apiserver's label-key rules locally so a
// bad key fails at flag-parse time, not at the SSA call inside the
// reconcile loop (where it would trigger the delete-all defence layer).
func validateLabelKey(key string) error {
	prefix, name, hasPrefix := strings.Cut(key, "/")
	if !hasPrefix {
		name = prefix
		prefix = ""
	}

	if name == "" || len(name) > maxDNS1123LabelLen {
		return errors.Errorf(
			"external-dns-label key %q: name part must be 1..63 chars (got %d)",
			key, len(name))
	}

	if !labelNameRE.MatchString(name) {
		return errors.Errorf("external-dns-label key %q has invalid name part %q", key, name)
	}

	if !hasPrefix {
		return nil
	}

	const maxLabelPrefixLen = 253
	if prefix == "" || len(prefix) > maxLabelPrefixLen {
		return errors.Errorf(
			"external-dns-label key %q: prefix part must be 1..%d chars (got %d)",
			key, maxLabelPrefixLen, len(prefix))
	}

	if !labelPrefixRE.MatchString(prefix) {
		return errors.Errorf(
			"external-dns-label key %q has invalid prefix part %q "+
				"(must be a DNS-1123 subdomain: lowercase alphanumeric, "+
				"dashes between segments, segments separated by dots)",
			key, prefix)
	}

	return nil
}

func (c *ControllerConfig) validateExternalDNSOutput() error {
	switch c.ExternalDNSOutput {
	case OutputCRD, "":
		// Empty defaults to CRD elsewhere; both are valid here. We
		// still require a trailing '/' on AnnotationPrefix when the
		// operator set it explicitly — the field is unused in CRD mode
		// today but a flip to OutputService later would silently fail
		// validation only at flip time, leaving a confusing config.
		// Catch the typo at parse time regardless of mode.
		if c.ExternalDNSAnnotationPrefix != "" &&
			!strings.HasSuffix(c.ExternalDNSAnnotationPrefix, "/") {
			return errors.Errorf(
				"external-dns-annotation-prefix %q must end with '/' (annotation key namespace separator)",
				c.ExternalDNSAnnotationPrefix)
		}

		return nil
	case OutputService:
		// Service-mode REQUIRES a non-empty annotation-prefix —
		// without it, hostname/target/ttl annotations have no
		// addressable key and external-dns ignores the Service.
		if c.ExternalDNSAnnotationPrefix == "" {
			return errors.New(
				"external-dns-output=service requires --external-dns-annotation-prefix " +
					"(e.g. 'external-dns.alpha.kubernetes.io/' or your internal-dns prefix)")
		}

		if !strings.HasSuffix(c.ExternalDNSAnnotationPrefix, "/") {
			return errors.Errorf(
				"external-dns-annotation-prefix %q must end with '/' (annotation key namespace separator)",
				c.ExternalDNSAnnotationPrefix)
		}

		return nil
	default:
		return errors.Errorf("unknown external-dns-output %q (want 'crd' or 'service')", c.ExternalDNSOutput)
	}
}

func (c *ControllerConfig) validateExternalDNSTarget() error {
	if c.ExternalDNSProxyIP == "" && c.ExternalDNSProxyService == "" {
		return errors.New(
			"external-dns mode requires either proxy-ip or external-dns-proxy-service " +
				"to be set so the reconciler can resolve a stable A-record target",
		)
	}

	if c.ExternalDNSProxyIP != "" && net.ParseIP(c.ExternalDNSProxyIP) == nil {
		return errors.Errorf("external-dns-proxy-ip %q is not a valid IP literal", c.ExternalDNSProxyIP)
	}

	return nil
}

func (c *ControllerConfig) validateExternalDNSScalars() error {
	if c.ExternalDNSRecordTTL < 1 || c.ExternalDNSRecordTTL > maxRecordTTLSeconds {
		return errors.Errorf(
			"external-dns-record-ttl=%d outside [1, %d] seconds",
			c.ExternalDNSRecordTTL, maxRecordTTLSeconds)
	}

	if c.ExternalDNSNamespace != "" {
		if len(c.ExternalDNSNamespace) > maxDNS1123LabelLen {
			return errors.Errorf(
				"external-dns-namespace %q exceeds the %d-char RFC 1123 label limit",
				c.ExternalDNSNamespace, maxDNS1123LabelLen)
		}

		if !dns1123LabelRE.MatchString(c.ExternalDNSNamespace) {
			return errors.Errorf("external-dns-namespace %q is not a valid RFC 1123 label", c.ExternalDNSNamespace)
		}
	}

	return nil
}

func validateAnnotationKeys(annotations map[string]string) error {
	for key := range annotations {
		if !annotationKeyRE.MatchString(key) {
			return errors.Errorf("external-dns-annotation key %q has invalid characters", key)
		}

		if slices.Contains(reservedAnnotationKeys, key) {
			return errors.Errorf(
				"external-dns-annotation key %q is reserved by ouroboros — "+
					"a misconfigured passthrough would cause every Build to fail "+
					"and trigger a delete-all on subsequent reconcile",
				key)
		}
	}

	return nil
}

// AnnotationFlag implements flag.Value so --external-dns-annotation can be
// repeated to build up a map.
type AnnotationFlag struct {
	Map map[string]string
}

// String renders the current set in a stable way for flag.PrintDefaults. The
// flag default is the empty map.
func (annoFlag *AnnotationFlag) String() string {
	if annoFlag == nil || len(annoFlag.Map) == 0 {
		return ""
	}

	parts := make([]string, 0, len(annoFlag.Map))
	for key, value := range annoFlag.Map {
		parts = append(parts, key+"="+value)
	}

	return strings.Join(parts, ",")
}

// Set parses one "key=value" pair and adds it to the map. Repeated keys
// overwrite — last one wins, mirroring how flag values would normally
// behave when supplied twice.
func (annoFlag *AnnotationFlag) Set(raw string) error {
	idx := strings.IndexByte(raw, '=')
	// Empty value (idx == len(raw)-1) is intentionally accepted: both
	// annotations and labels may carry empty strings as valid values
	// (e.g. a presence-marker label with no payload). Only a missing
	// key (idx <= 0) is rejected.
	if idx <= 0 {
		return errors.Errorf("expected key=value, got %q", raw)
	}

	if annoFlag.Map == nil {
		annoFlag.Map = make(map[string]string)
	}

	annoFlag.Map[raw[:idx]] = raw[idx+1:]

	return nil
}

// ParseControllerFlags parses argv (without program name) and OUROBOROS_*
// environment variables into a ControllerConfig. Invalid env values fail
// fast (joined error) instead of being silently dropped.
func ParseControllerFlags(args []string) (ControllerConfig, error) {
	cfg := DefaultController()

	envErr := applyControllerEnv(&cfg)
	if envErr != nil {
		return ControllerConfig{}, errors.Wrap(envErr, "parse controller env vars")
	}

	flagSet := flag.NewFlagSet("controller", flag.ContinueOnError)
	mode := string(cfg.Mode)
	annotations := AnnotationFlag{Map: cfg.ExternalDNSAnnotations}
	labels := AnnotationFlag{Map: cfg.ExternalDNSLabels}
	output := string(cfg.ExternalDNSOutput)

	registerCoreFlags(flagSet, &cfg, &mode)
	registerCorednsFlags(flagSet, &cfg)
	registerCorednsImportFlags(flagSet, &cfg)
	registerEtcHostsFlags(flagSet, &cfg)
	registerExternalDNSFlags(flagSet, &cfg, &annotations, &labels, &output)

	parseErr := flagSet.Parse(args)
	if parseErr != nil {
		return ControllerConfig{}, errors.Wrap(parseErr, "parse controller flags")
	}

	cfg.Mode = Mode(mode)
	cfg.ExternalDNSAnnotations = annotations.Map
	cfg.ExternalDNSLabels = labels.Map
	cfg.ExternalDNSOutput = ExternalDNSOutput(output)

	// ClusterDomain stays empty if neither flag nor env supplied a
	// value. Resolve via /etc/resolv.conf so the binary always has a
	// concrete cluster-domain to log/use, with DefaultClusterDomain as
	// the last-resort fallback (file missing, ambiguous search list).
	if cfg.ClusterDomain == "" {
		cfg.ClusterDomain = DetectClusterDomain("")
	}

	validateErr := cfg.Validate()
	if validateErr != nil {
		return ControllerConfig{}, validateErr
	}

	return cfg, nil
}

func registerCoreFlags(flagSet *flag.FlagSet, cfg *ControllerConfig, mode *string) {
	flagSet.StringVar(mode, "mode", *mode, ModeFlagUsage())
	flagSet.StringVar(&cfg.KubeConfig, "kubeconfig", cfg.KubeConfig, "kubeconfig path (empty = in-cluster)")
	flagSet.BoolVar(&cfg.EnableGatewayAPI, "gateway-api", cfg.EnableGatewayAPI,
		"watch Gateway API resources (Gateway, HTTPRoute, GRPCRoute) in addition to Ingress")
	flagSet.DurationVar(&cfg.ResyncPeriod, "resync", cfg.ResyncPeriod, "informer resync period")
	flagSet.StringVar(&cfg.IngressClass, "ingress-class", cfg.IngressClass,
		"only watch Ingresses with this spec.ingressClassName (empty = all)")
	flagSet.StringVar(&cfg.GatewayClass, "gateway-class", cfg.GatewayClass,
		"only watch Gateways with this spec.gatewayClassName and attached HTTPRoutes/GRPCRoutes (empty = all)")
	flagSet.StringVar(&cfg.ClusterDomain, "cluster-domain", cfg.ClusterDomain,
		"Kubernetes cluster DNS domain (empty = auto-detect from /etc/resolv.conf)")
	flagSet.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel,
		"slog handler verbosity: debug, info, warn, error")
}

func registerCorednsFlags(flagSet *flag.FlagSet, cfg *ControllerConfig) {
	flagSet.StringVar(&cfg.CorednsNamespace, "coredns-namespace", cfg.CorednsNamespace, "namespace of the CoreDNS ConfigMap")
	flagSet.StringVar(&cfg.CorednsConfigMap, "coredns-configmap", cfg.CorednsConfigMap, "name of the CoreDNS ConfigMap")
	flagSet.StringVar(&cfg.CorednsKey, "coredns-key", cfg.CorednsKey, "data key of the Corefile inside the ConfigMap")
	flagSet.StringVar(&cfg.ProxyFQDN, "proxy-fqdn", cfg.ProxyFQDN, "FQDN to redirect rewrites to (must end in '.')")
	flagSet.StringVar(&cfg.ProxyServiceName, "proxy-service-name", cfg.ProxyServiceName,
		"in-cluster Service name of the ouroboros-proxy. Used to compose --proxy-fqdn at runtime "+
			"when the explicit flag is empty (platform-agnostic mode — chart can omit cluster-domain)")
	flagSet.StringVar(&cfg.ProxyServiceNamespace, "proxy-service-namespace", cfg.ProxyServiceNamespace,
		"in-cluster Namespace of the ouroboros-proxy Service. Used together with --proxy-service-name "+
			"and --cluster-domain to compose --proxy-fqdn at runtime")
}

func registerCorednsImportFlags(flagSet *flag.FlagSet, cfg *ControllerConfig) {
	flagSet.StringVar(&cfg.CorednsImportNamespace, "coredns-import-namespace", cfg.CorednsImportNamespace,
		"namespace of the separate ConfigMap imported by the CoreDNS Corefile (coredns-import mode)")
	flagSet.StringVar(&cfg.CorednsImportConfigMap, "coredns-import-configmap", cfg.CorednsImportConfigMap,
		"name of the separate ConfigMap imported by the CoreDNS Corefile (coredns-import mode)")
	flagSet.StringVar(&cfg.CorednsImportKey, "coredns-import-key", cfg.CorednsImportKey,
		"data key inside the import ConfigMap that holds the rewrite snippet (coredns-import mode)")
}

func registerEtcHostsFlags(flagSet *flag.FlagSet, cfg *ControllerConfig) {
	flagSet.StringVar(&cfg.EtcHostsPath, "etc-hosts", cfg.EtcHostsPath, "path to host-mounted /etc/hosts (etc-hosts mode)")
	flagSet.StringVar(&cfg.ProxyIP, "proxy-ip", cfg.ProxyIP, "ClusterIP of the ouroboros-proxy Service (etc-hosts mode)")
}

func registerExternalDNSFlags(flagSet *flag.FlagSet, cfg *ControllerConfig, annotations, labels *AnnotationFlag, output *string) {
	flagSet.StringVar(&cfg.ExternalDNSNamespace, "external-dns-namespace", cfg.ExternalDNSNamespace,
		"namespace where DNSEndpoint CRs are written (default: controller's own namespace)")
	flagSet.Int64Var(&cfg.ExternalDNSRecordTTL, "external-dns-record-ttl", cfg.ExternalDNSRecordTTL,
		"record TTL on emitted DNSEndpoint records (seconds, [1, 86400])")
	flagSet.StringVar(&cfg.ExternalDNSProxyIP, "external-dns-proxy-ip", cfg.ExternalDNSProxyIP,
		"override ClusterIP target for emitted records (default: discovered from proxy Service)")
	flagSet.StringVar(&cfg.ExternalDNSProxyService, "external-dns-proxy-service", cfg.ExternalDNSProxyService,
		"name of the proxy Service to discover ClusterIP from")
	flagSet.Var(annotations, "external-dns-annotation",
		"key=value annotation to attach to every emitted record "+
			"(DNSEndpoint in output=crd, headless Service in output=service; repeatable)")
	flagSet.Var(labels, "external-dns-label",
		"key=value label to attach to every emitted record "+
			"(DNSEndpoint in output=crd, headless Service in output=service; repeatable; "+
			"used by external-dns --label-filter to scope per-instance)")
	flagSet.StringVar(output, "external-dns-output", *output,
		`output kind in external-dns mode: "crd" (DNSEndpoint CRs) or "service" (annotated headless Services)`)
	flagSet.StringVar(&cfg.ExternalDNSAnnotationPrefix, "external-dns-annotation-prefix",
		cfg.ExternalDNSAnnotationPrefix,
		"annotation prefix (must end in '/') used in service output to render hostname/target/ttl keys")
}

func applyControllerEnv(cfg *ControllerConfig) error {
	var (
		errs    envErrors
		modeStr string
	)

	envString("CONTROLLER_MODE", &modeStr)

	if modeStr != "" {
		cfg.Mode = Mode(modeStr)
	}

	envString("CONTROLLER_KUBECONFIG", &cfg.KubeConfig)
	envString("CONTROLLER_CLUSTER_DOMAIN", &cfg.ClusterDomain)
	envString("CONTROLLER_LOG_LEVEL", &cfg.LogLevel)
	envBool(&errs, "CONTROLLER_GATEWAY_API", &cfg.EnableGatewayAPI)
	envDuration(&errs, "CONTROLLER_RESYNC", &cfg.ResyncPeriod)
	envString("CONTROLLER_COREDNS_NAMESPACE", &cfg.CorednsNamespace)
	envString("CONTROLLER_COREDNS_CONFIGMAP", &cfg.CorednsConfigMap)
	envString("CONTROLLER_COREDNS_KEY", &cfg.CorednsKey)
	envString("CONTROLLER_PROXY_FQDN", &cfg.ProxyFQDN)
	envString("CONTROLLER_PROXY_SERVICE_NAME", &cfg.ProxyServiceName)
	envString("CONTROLLER_PROXY_SERVICE_NAMESPACE", &cfg.ProxyServiceNamespace)
	envString("CONTROLLER_COREDNS_IMPORT_NAMESPACE", &cfg.CorednsImportNamespace)
	envString("CONTROLLER_COREDNS_IMPORT_CONFIGMAP", &cfg.CorednsImportConfigMap)
	envString("CONTROLLER_COREDNS_IMPORT_KEY", &cfg.CorednsImportKey)
	envString("CONTROLLER_ETC_HOSTS", &cfg.EtcHostsPath)
	envString("CONTROLLER_PROXY_IP", &cfg.ProxyIP)
	envString("CONTROLLER_INGRESS_CLASS", &cfg.IngressClass)
	envString("CONTROLLER_GATEWAY_CLASS", &cfg.GatewayClass)

	// ExternalDNSAnnotations and ExternalDNSLabels are set via repeatable
	// CLI flags (no env counterpart) — chart-only configuration surface.

	envString("CONTROLLER_EXTERNAL_DNS_NAMESPACE", &cfg.ExternalDNSNamespace)
	envInt64(&errs, "CONTROLLER_EXTERNAL_DNS_RECORD_TTL", &cfg.ExternalDNSRecordTTL)
	envString("CONTROLLER_EXTERNAL_DNS_PROXY_IP", &cfg.ExternalDNSProxyIP)
	envString("CONTROLLER_EXTERNAL_DNS_PROXY_SERVICE", &cfg.ExternalDNSProxyService)

	var outputStr string

	envString("CONTROLLER_EXTERNAL_DNS_OUTPUT", &outputStr)

	if outputStr != "" {
		cfg.ExternalDNSOutput = ExternalDNSOutput(outputStr)
	}

	envString("CONTROLLER_EXTERNAL_DNS_ANNOTATION_PREFIX", &cfg.ExternalDNSAnnotationPrefix)

	return errs.err()
}
