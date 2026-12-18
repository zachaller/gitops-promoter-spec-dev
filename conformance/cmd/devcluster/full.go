package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
)

// fullEnv is the environment of the full controller conformance suite (conformance/controllers):
// a main API server plus two remote ones ("dev" and "staging") reached through kubeconfig Secrets,
// and the test SCM server.
type fullEnv struct {
	envs      []*envtest.Environment
	scm       *exec.Cmd
	scmExited chan error // receives the SCM server's exit (once)
}

func (f *fullEnv) stop() {
	if f.scm != nil && f.scm.Process != nil {
		_ = syscall.Kill(-f.scm.Process.Pid, syscall.SIGTERM)
		select {
		case <-f.scmExited:
		case <-time.After(10 * time.Second):
		}
	}
	for _, e := range f.envs {
		_ = e.Stop()
	}
}

// startFull starts the full environment in dir and prints what a controller needs to run against it.
func startFull(dir, scmBin, token string, portBase int, webhookAddr string) (*fullEnv, error) {
	f := &fullEnv{}
	ctx := context.Background()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	// SCM server: plain-HTTP admin API on portBase, one HTTPS listener per provider on portBase+1...
	caFile := filepath.Join(dir, "scm-ca.pem")
	args := []string{
		fmt.Sprintf("--admin-addr=127.0.0.1:%d", portBase),
		"--ca-out=" + caFile, "--token=" + token,
		"--data-dir=" + filepath.Join(dir, "scm-data"),
	}
	providers := []string{"github", "gitlab", "azuredevops", "bitbucket", "gitea", "forgejo", "bitbucketdatacenter"}
	for i, p := range providers {
		args = append(args, fmt.Sprintf("--%s-addr=127.0.0.1:%d", p, portBase+1+i))
	}
	adminURL := fmt.Sprintf("http://127.0.0.1:%d", portBase)
	// Another SCM server already answering here would make the health check below pass for the wrong process.
	if err := waitHealthy(adminURL+"/healthz", time.Second); err == nil {
		return nil, fmt.Errorf("port %d is already serving an SCM server; stop it or pick another -scm-port-base", portBase)
	}
	scmLog, err := os.Create(filepath.Join(dir, "scm-server.log"))
	if err != nil {
		return nil, err
	}
	f.scm = exec.Command(scmBin, args...)
	f.scm.Stdout, f.scm.Stderr = scmLog, scmLog
	f.scm.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := f.scm.Start(); err != nil {
		return nil, fmt.Errorf("start scm server %s: %w", scmBin, err)
	}
	f.scmExited = make(chan error, 1)
	go func() { f.scmExited <- f.scm.Wait() }()
	if err := waitHealthy(adminURL+"/healthz", 30*time.Second); err != nil {
		f.stop()
		return nil, fmt.Errorf("scm server did not become healthy (log: %s): %w", scmLog.Name(), err)
	}

	scheme := k8sruntime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(promoterv1alpha1.AddToScheme(scheme))

	var crdDirs []string
	if v := os.Getenv("CONFORMANCE_CRD_DIR"); v != "" {
		crdDirs = filepath.SplitList(v)
	} else {
		root := repoRoot()
		crdDirs = []string{filepath.Join(root, "specs", "crds"), filepath.Join(root, "conformance", "testdata", "crds")}
	}

	names := []string{"main", "dev", "staging"}
	cfgs := map[string]*rest.Config{}
	kubeconfigs := map[string]string{}
	for _, name := range names {
		env := &envtest.Environment{CRDDirectoryPaths: crdDirs, ErrorIfCRDPathMissing: true}
		cfg, err := env.Start()
		if err != nil {
			f.stop()
			return nil, fmt.Errorf("start %s API server: %w", name, err)
		}
		f.envs = append(f.envs, env)
		cfgs[name] = cfg
		path := filepath.Join(dir, name+".kubeconfig")
		data, err := kubeconfigBytes(cfg, "default")
		if err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
		if err != nil {
			f.stop()
			return nil, err
		}
		kubeconfigs[name] = path
	}

	cl, err := client.New(cfgs["main"], client.Options{Scheme: scheme})
	if err != nil {
		f.stop()
		return nil, err
	}
	for _, remote := range []string{"dev", "staging"} {
		data, err := kubeconfigBytes(cfgs[remote], "default")
		if err != nil {
			f.stop()
			return nil, err
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: remote, Namespace: "default",
				Labels: map[string]string{"sigs.k8s.io/multicluster-runtime-kubeconfig": "true"},
			},
			Data: map[string][]byte{"kubeconfig": data},
		}
		if err := cl.Create(ctx, secret); err != nil {
			f.stop()
			return nil, fmt.Errorf("create kubeconfig Secret for %s: %w", remote, err)
		}
	}
	cc, err := shippedControllerConfiguration()
	if err != nil {
		f.stop()
		return nil, err
	}
	cc.Namespace = "default"
	if err := cl.Create(ctx, cc); err != nil {
		f.stop()
		return nil, fmt.Errorf("create ControllerConfiguration: %w", err)
	}

	fmt.Printf("export KUBECONFIG=%s\n", kubeconfigs["main"])
	fmt.Printf("export SSL_CERT_FILE=%s\n", caFile)
	fmt.Printf("export GIT_SSL_CAINFO=%s\n", caFile)
	fmt.Printf("export PROMOTER_WEBHOOK_RECEIVER_ADDR=%s\n", webhookAddr)
	fmt.Printf("# Controller namespace: default. Remote clusters: dev (%s), staging (%s); their kubeconfig Secrets\n",
		kubeconfigs["dev"], kubeconfigs["staging"])
	fmt.Println("#   are default/dev and default/staging in the main cluster.")
	fmt.Printf("# SCM server admin API: %s (GET /api/info lists the provider endpoints). Token accepted by every provider: %s\n",
		adminURL, token)
	for i, p := range providers {
		fmt.Printf("#   %-20s https://localhost:%d\n", p, portBase+1+i)
	}
	fmt.Printf("# Logs and data: %s\n", dir)
	return f, nil
}

func kubeconfigBytes(cfg *rest.Config, namespace string) ([]byte, error) {
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["admin"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "admin", Namespace: namespace}
	kc.CurrentContext = "envtest"
	return clientcmd.Write(*kc)
}

func waitHealthy(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:gosec,noctx // local test server
		if err == nil {
			var b bytes.Buffer
			_, _ = b.ReadFrom(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(b.String()))
		}
		last = err
		time.Sleep(200 * time.Millisecond)
	}
	return last
}

func runFull(dir, scmBin, token string, portBase int, webhookAddr string) {
	if scmBin == "" {
		scmBin = "scm-server"
		if self, err := os.Executable(); err == nil {
			if p := filepath.Join(filepath.Dir(self), "scm-server"); fileExists(p) {
				scmBin = p
			}
		}
	}
	f, err := startFull(dir, scmBin, token, portBase, webhookAddr)
	if err != nil {
		fail(err)
	}
	select {
	case err := <-f.scmExited:
		f.scmExited <- err // let stop() see it too
		f.stop()
		fail(fmt.Errorf("scm server exited during start-up (see %s): %v", filepath.Join(dir, "scm-server.log"), err))
	default:
	}
	fmt.Println("# Environment is up. Press Ctrl-C (or send SIGTERM) to stop it.")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case err := <-f.scmExited:
		f.scmExited <- err
		fmt.Fprintf(os.Stderr, "scm server exited (see %s): %v\n", filepath.Join(dir, "scm-server.log"), err)
		f.stop()
		os.Exit(1)
	}
	f.stop()
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
