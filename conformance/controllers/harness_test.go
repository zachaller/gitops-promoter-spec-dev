package controllers

// Black-box harness: the implementation under test runs as a separate process started from
// $CONFORMANCE_IMPL, and the scmserver (conformance/cmd/scm-server) runs as a separate process too. Specs only use
// the Kubernetes API, git over HTTPS against the scmserver, the scmserver admin API, and HTTP requests to
// the implementation's webhook receiver.
//
// Process contract (see conformance/specs/common.md): the implementation is started with
//   KUBECONFIG                      kubeconfig whose current context names the controller namespace
//   SSL_CERT_FILE, GIT_SSL_CAINFO   CA bundle that signs the scmserver's TLS certificates
//   PROMOTER_WEBHOOK_RECEIVER_ADDR  host:port the SCM webhook receiver listens on
// and stopped with SIGTERM.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
)

// repoRoot is the repository root (two levels above this file).
func repoRoot() string {
	_, file, _, _ := goruntime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// logDir is where implementation and scmserver logs go ($CONFORMANCE_LOG_DIR, or a temp dir).
var logDir = sync.OnceValue(func() string {
	d := os.Getenv("CONFORMANCE_LOG_DIR")
	if d == "" {
		var err error
		d, err = os.MkdirTemp("", "conformance-controllers-")
		if err != nil {
			panic(err)
		}
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		panic(err)
	}
	return d
})

// ---------- scmserver ----------

var scmServerCmd *exec.Cmd

// startSCMServer starts the scmserver binary ($CONFORMANCE_SCMSERVER_BIN, default bin/scm-server) with its
// admin API on $CONFORMANCE_SCM_PORT_BASE (default 9000) and one provider per following port.
func startSCMServer() suiteInfo {
	GinkgoHelper()
	bin := os.Getenv("CONFORMANCE_SCMSERVER_BIN")
	if bin == "" {
		bin = filepath.Join(repoRoot(), "bin", "scm-server")
	}
	base := 9000
	if v := os.Getenv("CONFORMANCE_SCM_PORT_BASE"); v != "" {
		var err error
		base, err = strconv.Atoi(v)
		Expect(err).NotTo(HaveOccurred())
	}
	caFile := filepath.Join(logDir(), "scm-server-ca.pem")
	addr := func(i int) string { return "127.0.0.1:" + strconv.Itoa(base+i) }
	args := []string{
		"--ca-out", caFile, "--token", defaultSCMToken, "--log-level", "info",
		"--admin-addr", addr(0), "--github-addr", addr(1), "--gitlab-addr", addr(2),
		"--azuredevops-addr", addr(3), "--bitbucket-addr", addr(4), "--gitea-addr", addr(5),
		"--forgejo-addr", addr(6), "--bitbucketdatacenter-addr", addr(7),
	}
	logFile, err := os.Create(filepath.Join(logDir(), "scm-server.log"))
	Expect(err).NotTo(HaveOccurred())
	scmServerCmd = exec.Command(bin, args...)
	scmServerCmd.Stdout, scmServerCmd.Stderr = logFile, logFile
	scmServerCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	Expect(scmServerCmd.Start()).To(Succeed(), "start %s (build it with: make scm-server)", bin)
	adminURL := "http://" + addr(0)
	Eventually(func() error {
		resp, err := http.Get(adminURL + "/healthz") //nolint:gosec,noctx // local test server
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}, 60*time.Second, 200*time.Millisecond).Should(Succeed(), "scmserver did not become healthy; see %s", logFile.Name())
	return suiteInfo{AdminURL: adminURL, CAFile: caFile}
}

func stopSCMServer() {
	if scmServerCmd != nil && scmServerCmd.Process != nil {
		_ = syscall.Kill(-scmServerCmd.Process.Pid, syscall.SIGTERM)
		_ = scmServerCmd.Wait()
	}
}

// ---------- implementation under test ----------

// implProcess is one running copy of the implementation under test.
type implProcess struct {
	name    string
	cmd     *exec.Cmd
	logPath string
	done    chan struct{}
	once    sync.Once
}

// startImpl writes a kubeconfig for cfg whose context namespace is namespace (the controller namespace)
// and starts $CONFORMANCE_IMPL (run with bash -c from the repository root) against it, with its webhook receiver on 127.0.0.1:webhookPort.
func startImpl(ctx context.Context, name string, cfg *rest.Config, namespace string, webhookPort int) *implProcess {
	GinkgoHelper()
	command := os.Getenv("CONFORMANCE_IMPL")
	Expect(command).NotTo(BeEmpty(), "set CONFORMANCE_IMPL to the command that starts the implementation under test")

	kubeconfig, err := createKubeConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	apiCfg, err := clientcmd.Load(kubeconfig)
	Expect(err).NotTo(HaveOccurred())
	for _, c := range apiCfg.Contexts {
		c.Namespace = namespace
	}
	kubeconfig, err = clientcmd.Write(*apiCfg)
	Expect(err).NotTo(HaveOccurred())
	prefix := fmt.Sprintf("impl-p%d-%s", GinkgoParallelProcess(), name)
	kubeconfigPath := filepath.Join(logDir(), prefix+".kubeconfig")
	Expect(os.WriteFile(kubeconfigPath, kubeconfig, 0o600)).To(Succeed())

	logPath := filepath.Join(logDir(), fmt.Sprintf("%s-%d.log", prefix, time.Now().UnixNano()))
	logFile, err := os.Create(logPath)
	Expect(err).NotTo(HaveOccurred())

	cmd := exec.Command("bash", "-c", command) //nolint:gosec // the command is the implementation under test
	cmd.Env = append(os.Environ(),
		"KUBECONFIG="+kubeconfigPath,
		"PROMOTER_WEBHOOK_RECEIVER_ADDR=127.0.0.1:"+strconv.Itoa(webhookPort),
	)
	if ca := os.Getenv(envSCMCAFile); ca != "" {
		cmd.Env = append(cmd.Env, "SSL_CERT_FILE="+ca, "GIT_SSL_CAINFO="+ca)
	}
	cmd.Dir = repoRoot()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	Expect(cmd.Start()).To(Succeed())
	p := &implProcess{name: name, cmd: cmd, logPath: logPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(p.done)
	}()
	GinkgoWriter.Printf("started implementation %q (pid %d), log %s\n", name, cmd.Process.Pid, logPath)
	return p
}

func (p *implProcess) exited() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop sends SIGTERM to the implementation's process group, then SIGKILL after 15 seconds.
func (p *implProcess) stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.exited() {
			return
		}
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(15 * time.Second):
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			<-p.done
		}
	})
}

// logTail returns the last n bytes of the implementation's log.
func (p *implProcess) logTail(n int) string {
	data, err := os.ReadFile(p.logPath)
	if err != nil {
		return err.Error()
	}
	if len(data) > n {
		data = data[len(data)-n:]
	}
	return string(data)
}

// waitForImplReady waits until the webhook receiver accepts connections and the controllers evaluate a
// canary object (a TimedCommitStatus whose PromotionStrategy does not exist gets a Ready condition).
func waitForImplReady(ctx context.Context, p *implProcess) {
	GinkgoHelper()
	By("waiting for the implementation's webhook receiver")
	Eventually(func() error {
		if p.exited() {
			return StopTrying("the implementation exited:\n" + p.logTail(4000))
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(webhookReceiverPort), time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}, 2*time.Minute, 250*time.Millisecond).Should(Succeed())

	By("waiting for the implementation's controllers")
	canary := &promoterv1alpha1.TimedCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: "conformance-canary", Namespace: "default"},
		Spec: promoterv1alpha1.TimedCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "conformance-canary-missing"},
			Environments: []promoterv1alpha1.TimedCommitStatusEnvironments{
				{Branch: "environment/canary", Duration: metav1.Duration{Duration: time.Second}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, canary)).To(Succeed())
	Eventually(func(g Gomega) {
		if p.exited() {
			g.Expect(StopTrying("the implementation exited:\n" + p.logTail(4000))).To(BeNil())
		}
		var got promoterv1alpha1.TimedCommitStatus
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(canary), &got)).To(Succeed())
		g.Expect(meta.FindStatusCondition(got.Status.Conditions, "Ready")).NotTo(BeNil())
	}, 2*time.Minute, 250*time.Millisecond).Should(Succeed())
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, canary))).To(Succeed())
}

// startExtraImpl starts another copy of the implementation against the main cluster with namespace as
// its controller namespace (it reads the ControllerConfiguration there, so each copy can have its own
// instance ID). It returns a function that stops it. Each extra copy gets its own webhook receiver port.
func startExtraImpl(ctx context.Context, namespace string) func() {
	GinkgoHelper()
	extraImplSeq++
	port := webhookReceiverPort + 100*extraImplSeq
	p := startImpl(ctx, "extra-"+namespace, cfg, namespace, port)
	return p.stop
}

var extraImplSeq int

// ensureNamespace creates namespace ns if it does not exist.
func ensureNamespace(ctx context.Context, ns string) {
	GinkgoHelper()
	err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	if err != nil && !isAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

func isAlreadyExists(err error) bool {
	var status interface{ Status() metav1.Status }
	return errors.As(err, &status) && status.Status().Reason == metav1.StatusReasonAlreadyExists
}

// loadShippedControllerConfigurationForTests loads deploy/base/controllerconfiguration.yaml
// (the same manifest wired into kustomize) and applies test metadata.
func loadShippedControllerConfigurationForTests(name string) (*promoterv1alpha1.ControllerConfiguration, error) {
	path := filepath.Join(repoRoot(), "deploy", "base", "controllerconfiguration.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read shipped controller configuration %s: %w", path, err)
	}
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := unmarshalYamlStrict(string(data), cc); err != nil {
		return nil, err
	}
	cc.ObjectMeta = metav1.ObjectMeta{
		Namespace:   "default",
		Name:        name,
		Labels:      cc.Labels,
		Annotations: cc.Annotations,
	}
	return cc, nil
}

// enqueueCTP is the black-box stand-in for the in-process CTP enqueue hook the original
// white-box suite used. It asks the implementation to reconcile a ChangeTransferPolicy the
// only way an outside client can without changing the object: a GitHub-style push webhook to
// the implementation's receiver whose "before" SHA is the CTP's proposed (or, failing that,
// active) hydrated SHA, which the receiver resolves to exactly that CTP. A CTP with no hydrated
// SHA in its status yet cannot be addressed by its own SHA (its active SHA may be shared with other
// CTPs on the same active branch, which makes the receiver ignore it, WH-21), and its failed
// evaluations may already have backed off to the configured slow delay. For such a CTP the call
// also sets the annotation ctpNudgeAnnotation, at most once per ctpNudgeInterval, which triggers an
// evaluation by CTP-70 (see CTP-75 and WH-93).
func enqueueCTP(namespace, name string) {
	GinkgoHelper()
	ctx := context.Background()
	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, ctp); err != nil {
		return
	}
	sha, branch := ctp.Status.Proposed.Hydrated.Sha, ctp.Spec.ProposedBranch
	if sha == "" {
		nudgeCTPByAnnotation(ctx, ctp)
		sha, branch = ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActiveBranch
	}
	if sha == "" {
		return
	}
	payload := buildGitHubWebhookPayload(sha, "refs/heads/"+branch)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/", webhookReceiverPort), strings.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", fmt.Sprintf("conformance-enqueue-%d", time.Now().UnixNano()))
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// ctpNudgeAnnotation is the annotation enqueueCTP sets on a CTP that cannot be addressed through
// the webhook receiver. Its value is a timestamp; only the change matters (CTP-70).
const ctpNudgeAnnotation = "conformance.promoter.argoproj.io/nudge"

// ctpNudgeInterval bounds how often enqueueCTP writes ctpNudgeAnnotation to one CTP, so that
// tight Eventually loops do not turn into a stream of writes.
const ctpNudgeInterval = time.Second

var (
	ctpNudgeMu   sync.Mutex
	ctpNudgeLast = map[types.NamespacedName]time.Time{}
)

func nudgeCTPByAnnotation(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	key := types.NamespacedName{Namespace: ctp.Namespace, Name: ctp.Name}
	now := time.Now()
	ctpNudgeMu.Lock()
	if now.Sub(ctpNudgeLast[key]) < ctpNudgeInterval {
		ctpNudgeMu.Unlock()
		return
	}
	ctpNudgeLast[key] = now
	ctpNudgeMu.Unlock()
	// A merge patch of one annotation: no resourceVersion, so it cannot conflict with the
	// implementation's own writes.
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, ctpNudgeAnnotation, strconv.FormatInt(now.UnixNano(), 10))
	_ = k8sClient.Patch(ctx, ctp.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(patch)))
}
