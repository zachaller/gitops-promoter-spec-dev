package pullrequest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// mergeTrailerKey is the trailer PR-30 adds to the merge commit message.
const mergeTrailerKey = "Pull-request-merge-time"

// mergeMessage builds PR-30's message: spec.commit.message with `Pull-request-merge-time: <now>` added the way
// `git interpret-trailers --trailer` does with no git configuration, trimmed of surrounding whitespace.
func mergeMessage(ctx context.Context, message string, now time.Time) (string, error) {
	trailer := mergeTrailerKey + ": " + now.UTC().Truncate(time.Second).Format(time.RFC3339)
	return interpretTrailers(ctx, message, trailer)
}

// interpretTrailers runs `git interpret-trailers --trailer <trailer>` with message on stdin, isolated from any
// system, global or repository configuration.
func interpretTrailers(ctx context.Context, message, trailer string) (string, error) {
	dir, err := os.MkdirTemp("", "promoter-trailer-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", "interpret-trailers", "--trailer", trailer)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+4)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GIT_") {
			continue
		}
		env = append(env, e)
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CEILING_DIRECTORIES="+dir,
		"HOME="+dir,
	)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(message)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return "", fmt.Errorf("%w: %s", err, s)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}
