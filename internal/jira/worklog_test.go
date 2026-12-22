package jira

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLastWorklogStart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("startAt") {
		case "0":
			fmt.Fprint(w, `{"startAt":0,"total":3,"worklogs":[{"started":"2026-10-01T12:00:00.000+0200"}]}`)
		case "1":
			fmt.Fprint(w, `{"startAt":1,"total":3,"worklogs":[{"started":"2026-10-01T11:00:00.123+0000"},{"started":"2026-09-30T16:00:00.000+0000"}]}`)
		default:
			http.Error(w, "unexpected offset", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	got, err := New(Credentials{BaseURL: srv.URL}).LastWorklogStart(t.Context(), "PROJ-123")
	if err != nil || got.UTC().Format(time.RFC3339Nano) != "2026-10-01T11:00:00.123Z" {
		t.Fatalf("latest start %v, %v", got, err)
	}
}

func TestLastWorklogStartRejectsIncompleteHistory(t *testing.T) {
	for _, bad := range []string{
		`{}`,
		`{"startAt":0,"total":1,"worklogs":[]}`,
		`{"startAt":1,"total":1,"worklogs":[{"started":"2026-10-01T12:00:00.000+0200"}]}`,
		`{"startAt":0,"total":1,"worklogs":[{"started":"bad"}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, bad)
		}))
		_, err := New(Credentials{BaseURL: srv.URL}).LastWorklogStart(t.Context(), "PROJ-123")
		srv.Close()
		if err == nil {
			t.Errorf("accepted worklog %s", bad)
		}
	}
}

func TestWorklogBoundary(t *testing.T) {
	created := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	assignment := `{"created":"2026-10-01T12:00:00.000+0000","items":[{"fieldId":"assignee","to":"owner"}]}`
	status := `{"created":"2026-10-01T10:00:00.000+0000","items":[{"field":"status","from":"1","to":"2","fromString":"Open","toString":"Coding"}]}`
	review := `{"created":"2026-10-01T11:00:00.000+0000","items":[{"fieldId":"status","from":"2","to":"3","fromString":"Coding","toString":"Review"}]}`
	working := []string{"Coding"}
	for _, tc := range []struct {
		name    string
		working []string
		events  []string
		want    time.Time
	}{
		{"created in work", working, nil, created},
		{"assignment ignored", working, []string{assignment}, created},
		{"no entry before review", working, []string{review, assignment}, created},
		{"entry before review", working, []string{status, review, assignment}, created.Add(2 * time.Hour)},
		{"no working statuses", nil, []string{status, review}, created},
		{"exact status name, not id", []string{"coding", "2"}, []string{status}, created},
		{"invalid status", working, []string{`{"created":"bad","items":[{"fieldId":"status","toString":"Coding"}]}`}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"startAt":0,"total":%d,"isLast":true,"values":[%s]}`, len(tc.events), strings.Join(tc.events, ","))
			}))
			defer srv.Close()
			got, err := New(Credentials{BaseURL: srv.URL}).WorklogBoundary(t.Context(), Issue{Key: "PROJ-123", Created: created}, tc.working)
			if !got.Equal(tc.want) || (err != nil) != tc.want.IsZero() {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
