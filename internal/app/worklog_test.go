package app

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

var loggedIssueCreated = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// serveLoggedWork gives transition fixtures a worklog after creation.
func serveLoggedWork(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/changelog"):
		fmt.Fprint(w, `{"startAt":0,"total":1,"isLast":true,"values":[{"created":"2026-10-01T10:00:00.000+0000","items":[{"fieldId":"status","fromString":"Open","toString":"In Progress"}]}]}`)
	case strings.HasSuffix(r.URL.Path, "/worklog"):
		fmt.Fprint(w, `{"startAt":0,"total":1,"worklogs":[{"started":"2026-10-01T11:00:00.000+0000"}]}`)
	default:
		return false
	}
	return true
}
