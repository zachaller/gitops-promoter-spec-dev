package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Identity of commits the controller creates (GIT-11).
const (
	promoterName  = "GitOps Promoter"
	promoterEmail = "GitOpsPromoter@argoproj.io"
)

// defaultTimeout bounds every git child process when the context has no deadline.
const defaultTimeout = 5 * time.Minute

// cmdError is a failed git command; its text is git's stderr (GIT-80).
type cmdError struct {
	args   []string
	stderr string
	err    error
}

func (e *cmdError) Error() string {
	if s := strings.TrimSpace(e.stderr); s != "" {
		return s
	}
	sub := ""
	if len(e.args) > 0 {
		sub = " " + e.args[0]
	}
	return fmt.Sprintf("git%s: %v", sub, e.err)
}

func (e *cmdError) Unwrap() error { return e.err }

// exitCode returns the exit code of a failed git command, or -1.
func exitCode(err error) int {
	var ce *cmdError
	if errors.As(err, &ce) {
		var ee *exec.ExitError
		if errors.As(ce.err, &ee) {
			return ee.ExitCode()
		}
	}
	return -1
}

// droppedEnv are inherited variables that would redirect or reconfigure our git processes.
var droppedEnv = map[string]bool{
	"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true, "GIT_OBJECT_DIRECTORY": true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true, "GIT_CEILING_DIRECTORIES": true,
	"GIT_ASKPASS": true, "SSH_ASKPASS": true, "GIT_TERMINAL_PROMPT": true, "GIT_CONFIG": true,
	"GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_SYSTEM": true, "GIT_CONFIG_NOSYSTEM": true, "GIT_CONFIG_COUNT": true,
	"GIT_CONFIG_PARAMETERS": true, "GIT_AUTHOR_NAME": true, "GIT_AUTHOR_EMAIL": true, "GIT_AUTHOR_DATE": true,
	"GIT_COMMITTER_NAME": true, "GIT_COMMITTER_EMAIL": true, "GIT_COMMITTER_DATE": true, "GIT_PROTOCOL": true,
	"GIT_NOTES_REF": true, "GIT_NOTES_DISPLAY_REF": true, "GIT_REPLACE_REF_BASE": true, "GIT_NO_REPLACE_OBJECTS": true,
	"GIT_SHALLOW_FILE": true, "GIT_QUARANTINE_PATH": true, "GIT_PREFIX": true, "GIT_EDITOR": true,
}

const credentialHelper = `!f() { test "$1" = get && printf 'username=%s\npassword=%s\n' "$PROMOTER_GIT_USERNAME" "$PROMOTER_GIT_PASSWORD"; }; f`

// buildEnv returns the environment of git child processes: the inherited environment (GIT-2 proxies and CA
// variables pass through) without variables that would redirect git, plus isolated configuration, credentials
// through an in-memory helper (never on the command line), the extra header (GIT-6) and no prompting (GIT-3).
func buildEnv(acc *Access) []string {
	var env []string
	for _, kv := range os.Environ() {
		k := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			k = kv[:i]
		}
		if droppedEnv[k] || strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") ||
			k == "PROMOTER_GIT_USERNAME" || k == "PROMOTER_GIT_PASSWORD" {
			continue
		}
		env = append(env, kv)
	}
	cfg := [][2]string{
		{"credential.helper", ""},
		{"credential.helper", credentialHelper},
		{"core.askPass", ""},
		{"gc.auto", "0"},
		{"maintenance.auto", "false"},
		{"fetch.writeCommitGraph", "false"},
		{"core.hooksPath", "/dev/null"},
		{"advice.detachedHead", "false"},
		{"init.defaultBranch", "main"},
		{"user.name", promoterName},
		{"user.email", promoterEmail},
		{"http.lowSpeedLimit", "1"},
		{"http.lowSpeedTime", "120"},
	}
	if acc != nil && acc.ExtraHeader != "" && acc.ExtraHeaderURLPrefix != "" {
		cfg = append(cfg, [2]string{"http." + acc.ExtraHeaderURLPrefix + ".extraHeader", acc.ExtraHeader})
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME="+promoterName,
		"GIT_AUTHOR_EMAIL="+promoterEmail,
		"GIT_COMMITTER_NAME="+promoterName,
		"GIT_COMMITTER_EMAIL="+promoterEmail,
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(cfg)),
	)
	if acc != nil {
		env = append(env, "PROMOTER_GIT_USERNAME="+acc.Username, "PROMOTER_GIT_PASSWORD="+acc.Password)
	}
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

// runGit runs git in dir (a bare repository; GIT_DIR is set) and returns stdout.
func runGit(ctx context.Context, dir string, env []string, stdin []byte, extraEnv []string, args ...string) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(append([]string{}, env...), "GIT_DIR="+dir), extraEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil && stderr.Len() == 0 {
			return stdout.Bytes(), &cmdError{args: args, stderr: "", err: fmt.Errorf("%w: %v", ctx.Err(), err)}
		}
		return stdout.Bytes(), &cmdError{args: args, stderr: stderr.String(), err: err}
	}
	return stdout.Bytes(), nil
}
