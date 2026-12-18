// Command devcluster starts the environment of the controller conformance suite, for developing an
// implementation against the specs without running the whole suite:
//
//   - a main Kubernetes API server whose controller namespace is `default`, with the CRDs and the shipped
//     ControllerConfiguration installed;
//   - two remote API servers, reached through kubeconfig Secrets `default/dev` and `default/staging`;
//   - the test SCM server (HTTPS APIs for every SCM provider plus a plain-HTTP admin API to create
//     repositories and inspect pull requests and commit statuses).
//
// Usage:
//
//	devcluster [-dir DIR] [-scm-server PATH] [-scm-token TOKEN] [-scm-port-base 9000] [-webhook-addr 127.0.0.1:3333]
//
// It prints the environment variables a controller needs (`export KUBECONFIG=...` and so on) and runs
// until interrupted (Ctrl-C or SIGTERM). No controllers run in it.
//
// Environment: CONFORMANCE_CRD_DIR (CRD YAML directories, separated by the OS list separator),
// CONFORMANCE_CONTROLLER_CONFIG (ControllerConfiguration YAML), KUBEBUILDER_ASSETS (directory with etcd
// and kube-apiserver; `make envtest` in the repository root fetches them).
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
)

func main() {
	dir := flag.String("dir", "", "directory for kubeconfigs, logs and SCM data (default: a new temporary directory)")
	scmBin := flag.String("scm-server", "", "SCM server binary (default: scm-server next to this program, then on PATH)")
	scmToken := flag.String("scm-token", "devtoken", "access token every SCM provider accepts")
	scmPortBase := flag.Int("scm-port-base", 9000, "admin port of the SCM server; providers listen on the next 7 ports")
	webhookAddr := flag.String("webhook-addr", "127.0.0.1:3333", "PROMOTER_WEBHOOK_RECEIVER_ADDR to print")
	flag.Bool("full", true, "accepted for compatibility; the full environment is the only mode")
	flag.Parse()
	if *dir == "" {
		d, err := os.MkdirTemp("", "devcluster-")
		if err != nil {
			fail(err)
		}
		*dir = d
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if matches, _ := filepath.Glob(filepath.Join(repoRoot(), "bin", "k8s", "*-"+runtime.GOOS+"-"+runtime.GOARCH)); len(matches) > 0 {
			_ = os.Setenv("KUBEBUILDER_ASSETS", matches[0])
		}
	}
	runFull(*dir, *scmBin, *scmToken, *scmPortBase, *webhookAddr)
}

// repoRoot is the root of the repository this file was built from.
func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

// shippedControllerConfiguration reads the ControllerConfiguration the project ships
// (deploy/base/controllerconfiguration.yaml, or CONFORMANCE_CONTROLLER_CONFIG).
func shippedControllerConfiguration() (*promoterv1alpha1.ControllerConfiguration, error) {
	path := os.Getenv("CONFORMANCE_CONTROLLER_CONFIG")
	if path == "" {
		path = filepath.Join(repoRoot(), "deploy", "base", "controllerconfiguration.yaml")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := yaml.Unmarshal(data, cc); err != nil {
		return nil, err
	}
	// Installed under the name the specs give it (common.md); startFull sets the namespace.
	cc.ObjectMeta = metav1.ObjectMeta{Name: "promoter-controller-configuration"}
	return cc, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "devcluster:", err)
	os.Exit(1)
}
