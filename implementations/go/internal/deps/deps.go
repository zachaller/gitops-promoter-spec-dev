// Package deps pins third-party modules that module agents may import, so that go.mod/go.sum need no edits
// while several agents work in parallel. Nothing imports this package except cmd/promoter.
package deps

import (
	_ "github.com/golang-jwt/jwt/v5" // GitHub App JWT (M1)
	_ "github.com/robfig/cron/v3"    // cron schedules (M4, ScheduledCommitStatus)
)
