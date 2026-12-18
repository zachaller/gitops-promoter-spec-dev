// Command promoter is the GitOps Promoter controller process (common.md "Process contract").
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // IANA zones without relying on the host

	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/argocd"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/changetransferpolicy"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/commitstatus"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/controllerconfig"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/ctphistory"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/dependents"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gitcs"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gitrepository"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/promotionstrategy"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/pullrequest"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/restoreactivecommit"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/scheduled"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/scmprovider"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/timed"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/webrequest"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	_ "github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/deps"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/webhook"
)

// setups lists every controller in registration order. Module agents do not edit this list; their Setup
// functions are already in it.
var setups = []struct {
	name  string
	setup func(*core.Runtime) error
}{
	{"controllerconfiguration", controllerconfig.Setup},
	{"scmprovider", scmprovider.Setup},
	{"gitrepository", gitrepository.Setup},
	{"promotionstrategy", promotionstrategy.Setup},
	{"changetransferpolicy", changetransferpolicy.Setup},
	{"changetransferpolicyhistory", ctphistory.Setup},
	{"restoreactivecommit", restoreactivecommit.Setup},
	{"pullrequest", pullrequest.Setup},
	{"commitstatus", commitstatus.Setup},
	{"timedcommitstatus", timed.Setup},
	{"argocdcommitstatus", argocd.Setup},
	{"gitcommitstatus", gitcs.Setup},
	{"webrequestcommitstatus", webrequest.Setup},
	{"scheduledcommitstatus", scheduled.Setup},
	{"dependentssuccessfulcommitstatus", dependents.Setup},
}

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	os.Exit(run())
}

func fatal(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "promoter: "+format+"\n", args...)
	return 1
}

func run() int {
	verbose := flag.Int("v", 0, "log verbosity")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return 0
	}
	logger := zap.New(zap.UseDevMode(false), zap.Level(zapLevel(*verbose)))
	ctrl.SetLogger(logger)
	klog.SetLogger(logger)
	log := logger.WithName("setup")

	// Child processes (git) run in other directories: make path variables absolute.
	for _, v := range []string{"KUBECONFIG", "SSL_CERT_FILE", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH"} {
		if p := os.Getenv(v); p != "" && !filepath.IsAbs(p) && !strings.Contains(p, string(os.PathListSeparator)) {
			if abs, err := filepath.Abs(p); err == nil {
				_ = os.Setenv(v, abs)
			}
		}
	}

	// C-1, C-2: kubeconfig and controller namespace.
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")}, &clientcmd.ConfigOverrides{})
	raw, err := loader.RawConfig()
	if err != nil {
		return fatal("cannot load kubeconfig: %v", err)
	}
	kctx := raw.Contexts[raw.CurrentContext]
	if kctx == nil || kctx.Namespace == "" {
		return fatal("the kubeconfig's current context sets no namespace")
	}
	namespace := kctx.Namespace
	restCfg, err := loader.ClientConfig()
	if err != nil {
		return fatal("cannot build client config: %v", err)
	}
	restCfg.QPS = 200
	restCfg.Burst = 400

	// C-8: trusted CAs.
	roots, err := core.LoadRootCAs()
	if err != nil {
		return fatal("%v", err)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	// C-9, C-10, C-13, C-20: read the ControllerConfiguration before anything else.
	direct, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return fatal("cannot create client: %v", err)
	}
	cc, err := readConfig(direct, namespace)
	if err != nil {
		return fatal("cannot read ControllerConfiguration %s/%s: %v", namespace, v1alpha1.ControllerConfigurationName, err)
	}
	log.Info("start-up configuration", "version", version, "namespace", namespace, "instanceID", cc.Spec.InstanceID, "scope", cc.Spec.Scope)

	rt := &core.Runtime{
		Scheme:         scheme,
		RESTConfig:     restCfg,
		Namespace:      namespace,
		InstanceID:     cc.Spec.InstanceID,
		Startup:        cc,
		NamespaceScope: cc.Spec.Scope == "Namespace",
		RootCAs:        roots,
	}
	if rt.Kube, err = kubernetes.NewForConfig(restCfg); err != nil {
		return fatal("%v", err)
	}
	if rt.Dynamic, err = dynamic.NewForConfig(restCfg); err != nil {
		return fatal("%v", err)
	}
	if rt.Discovery, err = discovery.NewDiscoveryClientForConfig(restCfg); err != nil {
		return fatal("%v", err)
	}
	if rt.GitWorkDir, err = os.MkdirTemp("", "promoter-git-"); err != nil {
		return fatal("%v", err)
	}
	defer os.RemoveAll(rt.GitWorkDir)

	mgr, err := newManager(rt, restCfg)
	if err != nil {
		return fatal("cannot create manager: %v", err)
	}
	rt.Mgr = mgr
	rt.API = mgr.GetAPIReader()
	rt.Client = core.NewClient(mgr.GetClient(), mgr.GetRESTMapper(), scheme)
	rt.Events = core.NewRecorder(rt.Kube, scheme)

	// Process lifetime: signals (C-3) and drift (C-28) both cancel ctx.
	ctx, cancel := context.WithCancel(ctrl.LoggerInto(context.Background(), logger))
	defer cancel()
	var stopOnce sync.Once
	stop := func(reason string, grace time.Duration) {
		stopOnce.Do(func() {
			log.Info("stopping", "reason", reason)
			cancel()
			// Hard deadline: C-3 (15 s after a signal) and C-28 (30 s after drift).
			time.AfterFunc(grace, func() {
				fmt.Fprintln(os.Stderr, "promoter: graceful shutdown timed out, exiting")
				os.Exit(0)
			})
		})
	}
	rt.Shutdown = func(reason string) { stop(reason, 12*time.Second) }
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		s := <-sigs
		stop("signal "+s.String(), 12*time.Second)
	}()

	for _, s := range setups {
		if err := s.setup(rt); err != nil {
			return fatal("cannot set up %s controller: %v", s.name, err)
		}
	}

	go rt.Events.Run(ctx)

	// Runnables of the default group start after the manager's caches have synced, together with the
	// controllers; this one tells us that point has been reached.
	started := make(chan struct{})
	if err := mgr.Add(manager.RunnableFunc(func(context.Context) error { close(started); return nil })); err != nil {
		return fatal("%v", err)
	}

	mgrErr := make(chan error, 1)
	go func() { mgrErr <- mgr.Start(ctx) }()

	// Start-up is done when the caches are in sync; only then open the webhook receiver (C-9).
	syncCtx, syncCancel := context.WithTimeout(ctx, 90*time.Second)
	select {
	case <-started:
	case <-syncCtx.Done():
	}
	synced := mgr.GetCache().WaitForCacheSync(syncCtx)
	syncCancel()
	if ctx.Err() != nil {
		return waitManager(mgrErr)
	}
	if !synced {
		log.Info("caches not synced after 90s; starting the webhook receiver anyway")
	}

	addr := os.Getenv("PROMOTER_WEBHOOK_RECEIVER_ADDR")
	if addr == "" {
		addr = ":3333"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		cancel()
		<-mgrErr
		return fatal("cannot listen on %s: %v", addr, err)
	}
	srv := &http.Server{Handler: webhook.NewHandler(rt), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error(err, "webhook receiver stopped")
		}
	}()
	log.Info("webhook receiver listening", "addr", ln.Addr().String())

	code := waitManager(mgrErr)
	shCtx, shCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(shCtx)
	shCancel()
	return code
}

func waitManager(mgrErr chan error) int {
	if err := <-mgrErr; err != nil {
		return fatal("manager stopped: %v", err)
	}
	return 0
}

func zapLevel(v int) zapcore.Level { return zapcore.Level(-v) }

// readConfig reads the ControllerConfiguration, retrying API errors for up to 15 s (C-9).
func readConfig(c client.Client, namespace string) (*v1alpha1.ControllerConfiguration, error) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		cc := &v1alpha1.ControllerConfiguration{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: v1alpha1.ControllerConfigurationName}, cc)
		cancel()
		if err == nil {
			return cc, nil
		}
		if apierrors.IsNotFound(err) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(time.Second)
	}
}

// newManager builds the controller-runtime manager with the instance-ID / scope filtered cache (C-14, C-21,
// C-22, C-23, C-27).
func newManager(rt *core.Runtime, cfg *rest.Config) (ctrl.Manager, error) {
	sel, err := labels.Parse(rt.InstanceSelectorString())
	if err != nil {
		return nil, err
	}
	cacheOpts := cache.Options{
		Scheme:               rt.Scheme,
		DefaultLabelSelector: sel,
		ByObject: map[client.Object]cache.ByObject{
			&v1alpha1.ControllerConfiguration{}: {
				Namespaces: map[string]cache.Config{rt.Namespace: {}},
				Label:      labels.Everything(),
				Field:      fields.OneTermEqualSelector("metadata.name", v1alpha1.ControllerConfigurationName),
			},
		},
	}
	if rt.NamespaceScope {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{rt.Namespace: {}}
	}
	return ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  rt.Scheme,
		Cache:                   cacheOpts,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          false,
		GracefulShutdownTimeout: ptr(8 * time.Second),
		Client: client.Options{Cache: &client.CacheOptions{
			// Secrets and Namespaces are read directly (and filtered by rt.Visible / rt.GetSecret).
			DisableFor: []client.Object{&corev1.Secret{}, &corev1.Namespace{}},
		}},
	})
}

func ptr[T any](v T) *T { return &v }
