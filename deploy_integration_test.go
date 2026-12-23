package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/testsudo"
)

// fakeJira records comments, transitions and fix version edits. The token
// belongs to the account "me"; assignees maps keys to other accounts ("" for
// nobody), and a key missing there is assigned to "me". handedOver lists keys
// whose history shows them handed over from "me". versions are the versions of
// project PROJ, fixVersions the version ids each item has; failEdit lists keys
// whose edit Jira refuses.
type fakeJira struct {
	mu         sync.Mutex
	comments   map[string][]string
	moved      []string
	statuses   map[string]string
	assignees  map[string]string
	handedOver []string
	failAll    bool
	// noTransitionCategory leaves the category out of the statuses the
	// transitions lead to.
	noTransitionCategory bool
	failMyself           int
	failIssues           map[string]int
	issueReads           map[string]int
	changeIssueRead      map[string]int
	changeStatus         map[string]string
	changeAssignee       map[string]string
	requests             int
	nonGET               []string
	versions             []map[string]any
	otherVersions        []map[string]any // of project OTHER
	versionRequests      int
	reviewSearchRequests int
	reviewSearchJQL      []string
	versionPageSize      int
	fixVersions          map[string][]string
	edits                []string
	editRequests         []fakeIssueEditRequest
	failEdit             []string
	failTransitions      []string
	failNotifyUsers      bool
	failComments         []string
	// approvers maps a version id to the statuses of its approvers.
	approvers            map[string][]string
	failVersionApprovers bool
	// parents maps a subtask's key to its parent's.
	parents map[string]string
	// assigned records "KEY to account" for every assignment, failAssign
	// lists keys whose assignment Jira refuses.
	assigned   []string
	failAssign []string
	// labels maps a key to its labels.
	labels map[string][]string
	// manageVersions is the token's MANAGE_VERSIONS permission.
	manageVersions bool
	// types maps a key to its issue type, Task by default.
	types       map[string]string
	unestimated []string
	worklogs    map[string][]time.Time
	failWorklog string
	// pages are the Confluence pages by id; page 500 is the parent.
	pages map[string]*fakePage
	// written are the comments people wrote, beside graft's in comments;
	// entered maps a key to when its history shows it come into In
	// Progress.
	written map[string][]fakeComment
	entered map[string]time.Time
	// changelogDown fails every read of a history.
	changelogDown     bool
	changelogReads    map[string]int
	changelogPageFail int
	// statusMoves are the status changes a key's history shows.
	statusMoves       map[string][]fakeStatusMove
	statusMoveRecords map[string][][]fakeStatusMove
	// fixChanges are the changes of a key's fix versions its history shows;
	// created maps a key to when it was created, with the fix versions it
	// has, if its history shows no change of them.
	fixChanges map[string][]fakeFixChange
	created    map[string]time.Time
}

// fakeStatusMove is one status change in an item's history.
type fakeIssueEditRequest struct {
	key, notifyUsers string
}

type fakeStatusMove struct {
	at         time.Time
	from, to   string
	authorID   string
	authorName string
}

// fakeFixChange is one change of an item's fix versions in its history.
type fakeFixChange struct {
	at     time.Time
	id     string
	added  bool
	author string
}

type fakeComment struct {
	author, text string
	created      time.Time
}

type fakePage struct {
	id, title, parent, body string
	version                 int
}

// fakeTransitions are the moves every item offers, by id.
var fakeTransitions = map[string]string{"31": "Testing", "41": "Ready for release", "51": "Done"}

func (j *fakeJira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.requests++
	if r.Method != http.MethodGet {
		j.nonGET = append(j.nonGET, r.Method+" "+r.URL.Path)
	}
	if j.failAll {
		http.Error(w, "down for maintenance", http.StatusInternalServerError)
		return
	}
	if user, pass, ok := r.BasicAuth(); !ok || user != "me@example.com" || pass != "secret-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/myself" {
		if j.failMyself != 0 {
			failPastRetries(w, j.failMyself)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"accountId": "me", "displayName": "Me"})
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/project/PROJ/versions" {
		j.versionRequests++
		_ = json.NewEncoder(w).Encode(j.versions)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/project/OTHER/versions" {
		_ = json.NewEncoder(w).Encode(j.otherVersions)
		return
	}
	if j.versionsAPI(w, r) || j.confluenceAPI(w, r) {
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/user" {
		id := r.URL.Query().Get("accountId")
		if id == "approver0" {
			http.Error(w, "no such user", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"accountId": id, "displayName": "Name of " + id})
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/rest/api/3/version/"); ok && r.Method == http.MethodGet && r.URL.Query().Get("expand") == "approvers" {
		if j.failVersionApprovers {
			http.Error(w, "approvers unavailable", http.StatusInternalServerError)
			return
		}
		approvers := []any{}
		for i, status := range j.approvers[id] {
			approvers = append(approvers, map[string]string{"accountId": "approver" + strconv.Itoa(i), "status": status})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "approvers": approvers})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/rest/api/3/issue/"), "/")
	key := parts[0]
	switch {
	case len(parts) == 2 && parts[1] == "worklog":
		j.worklog(w, r, key)
	case r.Method == http.MethodPut && len(parts) == 1:
		j.edit(w, r, key)
	case r.Method == http.MethodPut && len(parts) == 2 && parts[1] == "assignee":
		var body struct {
			AccountID string `json:"accountId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AccountID == "" {
			http.Error(w, "unexpected assignee body", http.StatusBadRequest)
			return
		}
		if slices.Contains(j.failAssign, key) {
			http.Error(w, `{"errorMessages":["User cannot be assigned"]}`, http.StatusBadRequest)
			return
		}
		j.assigned = append(j.assigned, key+" to "+body.AccountID)
		if a, ok := j.assignees[key]; !ok || a == "me" {
			j.handedOver = append(j.handedOver, key)
		}
		j.assignees[key] = body.AccountID
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "comment":
		if slices.Contains(j.failComments, key) {
			http.Error(w, "comment unavailable", http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var doc struct {
			Body struct {
				Content []struct {
					Content []struct{ Text string } `json:"content"`
				} `json:"content"`
			} `json:"body"`
		}
		_ = json.Unmarshal(body, &doc)
		j.comments[key] = append(j.comments[key], doc.Body.Content[0].Content[0].Text)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "changelog":
		if j.changelogReads == nil {
			j.changelogReads = map[string]int{}
		}
		j.changelogReads[key]++
		if j.changelogPageFail > 0 && r.URL.Query().Get("startAt") != "0" {
			http.Error(w, "page unavailable", j.changelogPageFail)
			return
		}
		if j.changelogDown {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		var values []any
		if j.changelogPageFail > 0 && r.URL.Query().Get("startAt") == "0" {
			for range 100 {
				values = append(values, map[string]any{"created": fakeTimeLayout, "items": []any{map[string]any{"fieldId": "summary"}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"startAt": 0, "total": 101, "isLast": false, "values": values})
			return
		}
		if slices.Contains(j.handedOver, key) {
			values = append(values, map[string]any{"created": "2026-09-01T00:00:00.000+0000", "items": []any{map[string]any{"fieldId": "assignee", "from": "me", "to": j.assignees[key]}}})
		}
		if when, ok := j.entered[key]; ok {
			values = append(values, map[string]any{"created": when.Format(fakeTimeLayout), "items": []any{map[string]any{"fieldId": "status", "fromString": "Testing", "toString": "In Progress"}}})
		}
		for _, m := range j.statusMoves[key] {
			values = append(values, map[string]any{"created": m.at.Format(fakeTimeLayout), "author": map[string]string{"accountId": m.authorID, "displayName": m.authorName}, "items": []any{map[string]any{"fieldId": "status", "fromString": m.from, "toString": m.to}}})
		}
		for _, record := range j.statusMoveRecords[key] {
			if len(record) == 0 {
				continue
			}
			items := make([]any, 0, len(record))
			for _, move := range record {
				items = append(items, map[string]any{"fieldId": "status", "fromString": move.from, "toString": move.to})
			}
			first := record[0]
			values = append(values, map[string]any{"created": first.at.Format(fakeTimeLayout), "author": map[string]string{"accountId": first.authorID, "displayName": first.authorName}, "items": items})
		}
		for _, c := range j.fixChanges[key] {
			item := map[string]any{"field": "Fix Version", "fieldId": "fixVersions"}
			side := "from"
			if c.added {
				side = "to"
			}
			item[side], item[side+"String"] = c.id, j.versionName(c.id)
			author := c.author
			if author == "" {
				author = "Jane Doe"
			}
			values = append(values, map[string]any{"created": c.at.Format(fakeTimeLayout), "author": map[string]string{"displayName": author}, "items": []any{item}})
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
		_ = json.NewEncoder(w).Encode(map[string]any{"startAt": start, "total": start + len(values), "isLast": true, "values": values})
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "comment":
		j.listComments(w, key)
	case r.Method == http.MethodGet && len(parts) == 1:
		if j.issueReads == nil {
			j.issueReads = map[string]int{}
		}
		j.issueReads[key]++
		if j.changeIssueRead[key] != 0 && j.issueReads[key] > j.changeIssueRead[key] {
			if v := j.changeStatus[key]; v != "" {
				j.statuses[key] = v
			}
			if v := j.changeAssignee[key]; v != "" {
				j.assignees[key] = v
			}
		}
		if status := j.failIssues[key]; status != 0 {
			failPastRetries(w, status)
			return
		}
		var assignee any = map[string]string{"accountId": "me", "displayName": "Me"}
		if a, ok := j.assignees[key]; ok {
			assignee = nil
			if a != "" {
				name := "Colleague " + a
				if a == "anna" || a == "boris" || a == "deployer" {
					name = a
				}
				assignee = map[string]string{"accountId": a, "displayName": name}
			}
		}
		category := "indeterminate"
		switch j.statuses[key] {
		case "Done", "Won't do":
			category = "done"
		case "To Do":
			category = "new"
		}
		fixVersions := []any{}
		for _, id := range j.fixVersions[key] {
			fixVersions = append(fixVersions, j.issueFixVersion(id))
		}
		issueType := "Task"
		if t, ok := j.types[key]; ok {
			issueType = t
		}
		fields := map[string]any{
			"summary":     "Summary of " + key,
			"status":      map[string]any{"name": j.statuses[key], "statusCategory": map[string]string{"key": category}},
			"assignee":    assignee,
			"fixVersions": fixVersions,
			"issuetype":   map[string]any{"name": issueType, "subtask": j.parents[key] != ""},
			"labels":      append([]string{}, j.labels[key]...),
		}
		if !slices.Contains(j.unestimated, key) && strings.Contains(r.URL.Query().Get("fields"), "timetracking") {
			fields["timetracking"] = map[string]int{"originalEstimateSeconds": 14400}
		}
		if p := j.parents[key]; p != "" {
			fields["parent"] = map[string]string{"key": p}
		}
		if at, ok := j.created[key]; ok {
			fields["created"] = at.Format(fakeTimeLayout)
		} else if j.created == nil {
			fields["created"] = "2026-01-01T00:00:00.000+0000"
		}
		subtasks := []any{}
		for _, st := range slices.Sorted(maps.Keys(j.parents)) {
			if j.parents[st] == key {
				subtasks = append(subtasks, map[string]string{"key": st})
			}
		}
		fields["subtasks"] = subtasks
		transitions := []any{}
		for _, id := range slices.Sorted(maps.Keys(fakeTransitions)) {
			to := map[string]any{"name": fakeTransitions[id], "statusCategory": map[string]string{"key": "indeterminate"}}
			if fakeTransitions[id] == "Done" {
				to["statusCategory"] = map[string]string{"key": "done"}
			}
			if j.noTransitionCategory {
				delete(to, "statusCategory")
			}
			transitions = append(transitions, map[string]any{"id": id, "to": to})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"fields": fields, "transitions": transitions})
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "transitions":
		if slices.Contains(j.failTransitions, key) {
			http.Error(w, "transition unavailable", http.StatusInternalServerError)
			return
		}
		var body struct {
			Transition struct {
				ID string `json:"id"`
			} `json:"transition"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "unexpected transition body", http.StatusBadRequest)
			return
		}
		to, ok := fakeTransitions[body.Transition.ID]
		if !ok {
			http.Error(w, "unknown transition", http.StatusBadRequest)
			return
		}
		j.moved = append(j.moved, key)
		j.statuses[key] = to
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

// edit takes only an update that adds one fix version by id.
func (j *fakeJira) edit(w http.ResponseWriter, r *http.Request, key string) {
	notifyUsers := r.URL.Query().Get("notifyUsers")
	j.editRequests = append(j.editRequests, fakeIssueEditRequest{key: key, notifyUsers: notifyUsers})
	if notifyUsers == "false" && j.failNotifyUsers {
		http.Error(w, `{"errorMessages":["You do not have permission to edit this issue"]}`, http.StatusForbidden)
		return
	}
	var body struct {
		Fields map[string]any                            `json:"fields"`
		Update map[string][]map[string]map[string]string `json:"update"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Fields) > 0 || len(body.Update) != 1 || len(body.Update["fixVersions"]) != 1 {
		http.Error(w, "unexpected edit", http.StatusBadRequest)
		return
	}
	if id := body.Update["fixVersions"][0]["remove"]["id"]; id != "" {
		j.edits = append(j.edits, key+" remove "+id)
		j.fixVersions[key] = slices.DeleteFunc(j.fixVersions[key], func(v string) bool { return v == id })
		w.WriteHeader(http.StatusNoContent)
		return
	}
	id := body.Update["fixVersions"][0]["add"]["id"]
	if id == "" {
		http.Error(w, "no add id", http.StatusBadRequest)
		return
	}
	if slices.Contains(j.failEdit, key) {
		http.Error(w, `{"errors":{"fixVersions":"Field 'fixVersions' cannot be set."}}`, http.StatusBadRequest)
		return
	}
	j.edits = append(j.edits, key+" add "+id)
	j.fixVersions[key] = append(j.fixVersions[key], id)
	w.WriteHeader(http.StatusNoContent)
}

// versionsAPI serves the project, the permission, version changes and the
// fix version search; it tells whether the request was one of them.
func (j *fakeJira) versionsAPI(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/project/PROJ":
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "10000", "key": "PROJ"})
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/mypermissions":
		if r.URL.Query().Get("projectKey") != "PROJ" || r.URL.Query().Get("permissions") != "MANAGE_VERSIONS" {
			http.Error(w, "unexpected permission query", http.StatusBadRequest)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": map[string]any{"MANAGE_VERSIONS": map[string]bool{"havePermission": j.manageVersions}}})
	case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/version":
		var v map[string]any
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil || v["projectId"] != float64(10000) || v["name"] == "" {
			http.Error(w, "unexpected version", http.StatusBadRequest)
			return true
		}
		delete(v, "projectId")
		v["id"] = strconv.Itoa(30000 + len(j.versions))
		v["archived"] = false
		j.versions = append(j.versions, v)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(v)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/rest/api/3/version/"):
		id := strings.TrimPrefix(r.URL.Path, "/rest/api/3/version/")
		i := slices.IndexFunc(j.versions, func(v map[string]any) bool { return v["id"] == id })
		var fields map[string]any
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || i < 0 {
			http.Error(w, "unexpected version update", http.StatusBadRequest)
			return true
		}
		maps.Copy(j.versions[i], fields)
		_ = json.NewEncoder(w).Encode(j.versions[i])
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/search/jql":
		j.reviewSearchRequests++
		jql := r.URL.Query().Get("jql")
		j.reviewSearchJQL = append(j.reviewSearchJQL, jql)
		for key, limit := range j.changeIssueRead {
			if j.issueReads == nil {
				j.issueReads = map[string]int{}
			}
			j.issueReads[key]++
			if j.issueReads[key] > limit {
				if status := j.changeStatus[key]; status != "" {
					j.statuses[key] = status
				}
				if assignee := j.changeAssignee[key]; assignee != "" {
					j.assignees[key] = assignee
				}
			}
		}
		statusValues := []string{}
		if _, rest, ok := strings.Cut(jql, "status in ("); ok {
			values := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
			if err := json.Unmarshal([]byte("["+values+"]"), &statusValues); err != nil {
				http.Error(w, "invalid status JQL: "+jql, http.StatusBadRequest)
				return true
			}
		}
		keysIn := func(expr string) []string {
			start := strings.Index(expr, "(")
			if start < 0 {
				return nil
			}
			relativeEnd := strings.Index(expr[start+1:], ")")
			if relativeEnd < 0 {
				return nil
			}
			end := start + 1 + relativeEnd
			return strings.Split(strings.TrimSpace(expr[start+1:end]), ",")
		}
		selected := map[string]bool{}
		switch {
		case strings.HasPrefix(jql, "fixVersion = "):
			id := strings.TrimPrefix(jql, "fixVersion = ")
			id, _, _ = strings.Cut(id, " AND ")
			for key, ids := range j.fixVersions {
				if slices.Contains(ids, id) && (len(statusValues) == 0 || slices.Contains(statusValues, j.statuses[key])) {
					selected[key] = true
				}
			}
		case strings.HasPrefix(jql, "parent in ("):
			parents := keysIn(strings.TrimPrefix(jql, "parent in "))
			for key, parent := range j.parents {
				if slices.Contains(parents, parent) && slices.Contains(statusValues, j.statuses[key]) {
					selected[key] = true
				}
			}
		case strings.HasPrefix(jql, "key in ("):
			for _, key := range keysIn(strings.TrimPrefix(jql, "key in ")) {
				selected[key] = true
			}
		default:
			http.Error(w, "unexpected jql: "+jql, http.StatusBadRequest)
			return true
		}
		allIssues := slices.Sorted(maps.Keys(selected))
		issues := []any{}
		for _, key := range allIssues {
			if status := j.failIssues[key]; status != 0 {
				failPastRetries(w, status)
				return true
			}
			assigneeID, ok := j.assignees[key]
			var assignee any = map[string]string{"accountId": "me", "displayName": "Me"}
			if ok {
				assignee = nil
				if assigneeID != "" {
					assignee = map[string]string{"accountId": assigneeID, "displayName": assigneeID}
				}
			}
			fixVersions := []any{}
			for _, id := range j.fixVersions[key] {
				fixVersions = append(fixVersions, map[string]string{"id": id, "name": j.versionName(id)})
			}
			issues = append(issues, map[string]any{"key": key, "fields": map[string]any{
				"status": map[string]string{"name": j.statuses[key]}, "assignee": assignee,
				"fixVersions": fixVersions, "issuetype": map[string]bool{"subtask": j.parents[key] != ""},
				"parent": map[string]string{"key": j.parents[key]},
			}})
		}
		if j.versionPageSize > 0 {
			start, _ := strconv.Atoi(r.URL.Query().Get("nextPageToken"))
			if start > len(issues) {
				http.Error(w, "invalid nextPageToken", http.StatusBadRequest)
				return true
			}
			end := min(start+j.versionPageSize, len(issues))
			page := map[string]any{"issues": issues[start:end], "isLast": end == len(issues)}
			if end < len(issues) {
				page["nextPageToken"] = strconv.Itoa(end)
			}
			_ = json.NewEncoder(w).Encode(page)
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"issues": issues, "isLast": true})
		}
	default:
		return false
	}
	return true
}

// confluenceAPI serves the Confluence pages of one space, S1.
func (j *fakeJira) confluenceAPI(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/wiki/api/v2/pages") {
		return false
	}
	if j.pages == nil {
		j.pages = map[string]*fakePage{"500": {id: "500", title: "Changelog", version: 1}}
	}
	encode := func(p *fakePage) map[string]any {
		return map[string]any{"id": p.id, "title": p.title, "spaceId": "S1", "parentId": p.parent,
			"version": map[string]int{"number": p.version}, "body": map[string]any{"storage": map[string]string{"value": p.body}},
			"_links": map[string]string{"webui": "/spaces/S/pages/" + p.id}}
	}
	type pageBody struct {
		SpaceID, ParentID, Title, Status string
		Body                             struct{ Representation, Value string }
		Version                          struct{ Number int }
	}
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/wiki/api/v2/pages"), "/")
	switch {
	case r.Method == http.MethodGet && id != "":
		if p, ok := j.pages[id]; ok {
			_ = json.NewEncoder(w).Encode(encode(p))
			return true
		}
		http.Error(w, "no page", http.StatusNotFound)
	case r.Method == http.MethodGet:
		q := r.URL.Query()
		results := []any{}
		for _, p := range j.pages {
			if q.Get("space-id") == "S1" && q.Get("body-format") == "storage" && p.title == q.Get("title") {
				results = append(results, encode(p))
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	case r.Method == http.MethodPost:
		var b pageBody
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.SpaceID != "S1" || j.pages[b.ParentID] == nil || b.Body.Representation != "storage" || b.Status != "current" {
			http.Error(w, "unexpected page", http.StatusBadRequest)
			return true
		}
		for _, p := range j.pages {
			if p.title == b.Title {
				http.Error(w, "a page with this title already exists", http.StatusBadRequest)
				return true
			}
		}
		p := &fakePage{id: strconv.Itoa(600 + len(j.pages)), title: b.Title, parent: b.ParentID, body: b.Body.Value, version: 1}
		j.pages[p.id] = p
		_ = json.NewEncoder(w).Encode(encode(p))
	case r.Method == http.MethodPut:
		var b pageBody
		p := j.pages[id]
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || p == nil || b.Version.Number != p.version+1 || b.Title != p.title {
			http.Error(w, "unexpected page update", http.StatusConflict)
			return true
		}
		p.body, p.version = b.Body.Value, b.Version.Number
		_ = json.NewEncoder(w).Encode(encode(p))
	default:
		return false
	}
	return true
}

// page returns the body of the page with the title, "" for none.
func (j *fakeJira) page(title string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, p := range j.pages {
		if p.title == title {
			return p.body
		}
	}
	return ""
}

// version returns a copy of the version with the id.
func (j *fakeJira) version(id string) map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, v := range j.versions {
		if v["id"] == id {
			return maps.Clone(v)
		}
	}
	return nil
}

// versionNamed returns a copy of the version with the name.
func (j *fakeJira) versionNamed(name string) map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, v := range j.versions {
		if v["name"] == name {
			return maps.Clone(v)
		}
	}
	return nil
}

// issueFixVersion is a fix version as an issue shows it: id, name and, like
// Jira, whether it is released or archived.
func (j *fakeJira) issueFixVersion(id string) map[string]any {
	out := map[string]any{"id": id, "name": j.versionName(id)}
	for _, v := range slices.Concat(j.versions, j.otherVersions) {
		if v["id"] == id {
			for _, flag := range []string{"released", "archived"} {
				if set, ok := v[flag].(bool); ok {
					out[flag] = set
				}
			}
		}
	}
	return out
}

func (j *fakeJira) versionName(id string) string {
	for _, v := range slices.Concat(j.versions, j.otherVersions) {
		if v["id"] == id {
			return v["name"].(string)
		}
	}
	return "version " + id
}

func (j *fakeJira) setFailing() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failAll = true
}

// snapshot copies what the server recorded.
func (j *fakeJira) snapshot() (map[string][]string, []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	comments := map[string][]string{}
	for k, v := range j.comments {
		comments[k] = slices.Clone(v)
	}
	return comments, slices.Clone(j.moved)
}

type deployFixture struct {
	*fixture
	state   string
	jira    *fakeJira
	jiraURL func() string
}

func deployRepo(t *testing.T) *deployFixture {
	return newDeployFixture(t, deployConfig)
}

func (d *deployFixture) mustFixtureCommit(msg string) {
	d.t.Helper()
	d.mustVersionedCommit(d.work, msg, false)
}

// newDeployFixture builds a repository whose .graft.yaml is config(state, q),
// q quoting a path in the state directory, beside a fake Jira and a stand-in
// deploy script.
func newDeployFixture(t *testing.T, config func(state string, q func(string) string) string) *deployFixture {
	state := t.TempDir()
	jira := &fakeJira{
		comments:    map[string][]string{},
		fixVersions: map[string][]string{},
		statuses:    map[string]string{"PROJ-1": "In Progress", "PROJ-2": "Done", "PROJ-3": "In Progress", "PROJ-4": "To Do", "PROJ-5": "Testing", "PROJ-6": "Paused", "PROJ-7": "Blocked"},
		assignees:   map[string]string{"PROJ-3": "colleague", "PROJ-4": "", "PROJ-5": "reviewer"},
		handedOver:  []string{"PROJ-5"},
	}
	srv := httptest.NewServer(jira)
	t.Cleanup(srv.Close)

	cfgDir := t.TempDir()
	envFile := filepath.Join(cfgDir, "jira.env")
	writeFile(t, envFile, "JIRA_BASE_URL="+srv.URL+"\nJIRA_EMAIL=me@example.com\nJIRA_API_TOKEN=secret-token\n")
	writeUserConfig(t, cfgDir, "jira:\n  env_file: "+envFile+"\n")

	q := func(p string) string { return yamlQuote(filepath.Join(state, p)) }
	f := newRepo(t, map[string]string{
		".graft.yaml": config(state, q),
		"VERSION":     "1.0.0\n",
		// The stand-in deploy script records what it was given.
		"deploy.sh": `set -e
STATE=` + state + `
{ echo "target=$GRAFT_DEPLOY_TARGET env=$GRAFT_DEPLOY_ENV version=$GRAFT_DEPLOY_VERSION"; echo "sha=$GRAFT_DEPLOY_SHA"; echo "prev=$GRAFT_DEPLOY_PREVIOUS_SHA"; echo "args=$*"; echo "priority=$GRAFT_LOAD_PRIORITY"; echo "budget=$(cat "$GRAFT_LOAD_BUDGET.state")"; echo "budget file=$GRAFT_LOAD_BUDGET"; } > "$STATE/$GRAFT_DEPLOY_TARGET-run"
if [ -n "$GRAFT_TEST_DEPLOY_RELEASE" ]; then
  echo ready > "$STATE/deploy-ready"
  # A test that fails before it lets the script go must not leave it
  # waiting: it gives up after about a minute.
  n=0
  while [ ! -e "$GRAFT_TEST_DEPLOY_RELEASE" ]; do
    n=$((n + 1))
    if [ "$n" -gt 1200 ]; then echo "deploy.sh: never let go" >&2; exit 3; fi
    sleep 0.05
  done
fi
graft deploy check-head
if [ -n "$MOVE_HEAD" ]; then git -c core.hooksPath=/dev/null commit -q --allow-empty -m moved; fi
echo "$GRAFT_DEPLOY_VERSION" > "$STATE/$GRAFT_DEPLOY_TARGET-version"
exit "${DEPLOY_EXIT:-0}"
`,
	}, "origin")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir)
	// The fixture needs the version bump and published base for deploy tests.
	f.write("VERSION", "1.0.1\n")
	f.git("add", "-A")
	f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	return &deployFixture{fixture: f, state: state, jira: jira, jiraURL: func() string { return srv.URL }}
}

func deployConfig(state string, q func(string) string) string {
	return `schema: 1
version: {mode: file}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    test:
      env: local
      run: [sh, deploy.sh]
      version: 'cat ` + filepath.Join(state, "test-version") + `'
      deployed_sha: {path: ` + q("test-sha") + `}
      release_notes: {transitions: [{from: [In Progress], to: Testing}]}
      status: 'echo test runs; cat ` + filepath.Join(state, "test-version") + `'
      logs: "printf 'a\nerror one\nb\nerror two\n' | tail -n {lines}"
    uat:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: ` + q("uat-sha") + `}
      release_notes: {transitions: [{from: [In Progress], to: Testing}], fix_version: {prefix: "Product v"}}
    sub:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: ` + q("sub-sha") + `}
      release_notes: {transitions: [{from: [In Progress], to: Testing, assign: qa, keep_assignee_labels: [internal]}, {from: [Ready for release], to: Done}], subtasks: true}
    stage:
      env: local
      run: [sh, deploy.sh]
      requires: test
    prod:
      env: local
      run: [sh, deploy.sh]
      requires: test
      confirm: sudo
    live:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: ` + q("live-sha") + `}
      approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}
    gate:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: ` + q("gate-sha") + `}
      approved_release: {statuses: [Ready for release, Done]}
release_notes:
  jira:
    project_keys: [PROJ]
    require_time: true
    skip_statuses: [Blocked]
    skip_keys: [PROJ-40]
`
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (d *deployFixture) stateFile(name string) string {
	path := filepath.Join(d.state, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		d.t.Fatalf("reading state file %s: %v", path, err)
	}
	return string(data)
}

func (d *deployFixture) stateExists(name string) bool {
	d.t.Helper()
	_, err := os.Stat(filepath.Join(d.state, name))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		d.t.Fatalf("checking state file %s: %v", filepath.Join(d.state, name), err)
	}
	return true
}

func TestDeployRefusesUnpublishedWork(t *testing.T) {
	d := deployRepo(t)
	d.write("extra.txt", "x\n")
	if out, code := d.graft("", "deploy", "test"); code == 0 || !strings.Contains(out, "not clean") {
		t.Errorf("dirty tree: %d\n%s", code, out)
	}
	d.git("add", "-A")
	d.run(d.work, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "local only")
	if out, code := d.graft("", "deploy", "test"); code == 0 || !strings.Contains(out, "is not origin/feature/PROJ-42-thing") {
		t.Errorf("unpushed commit: %d\n%s", code, out)
	}
	if d.stateExists("test-run") {
		t.Error("the deploy script ran")
	}
}

func TestDeployRunsScriptAndPostsReleaseNotes(t *testing.T) {
	d := deployRepo(t)
	out := d.mustGraft("deploy", "test", "--", "--skip-tests", "two words")
	head := d.git("rev-parse", "HEAD")
	run := d.stateFile("test-run")
	for _, want := range []string{"target=test env=local version=1.0.1", "sha=" + head, "prev=\n", "args=--skip-tests two words", "priority=graft deploy test",
		`"remaining":600000000000`, `"total":600000000000`} {
		if !strings.Contains(run, want) {
			t.Errorf("script did not get %q:\n%s", want, run)
		}
	}
	// The budget for waiting goes with the deploy.
	if _, file, ok := strings.Cut(run, "budget file="); !ok {
		t.Errorf("no budget file:\n%s", run)
	} else {
		budget := strings.TrimSpace(file)
		for _, path := range []string{budget + ".state", budget, budget + ".total", budget + ".intervals", budget + ".lock", budget + ".until"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("budget file outlived the deploy at %s: %v", path, err)
			}
		}
	}
	if !strings.Contains(out, "HEAD is still") {
		t.Errorf("check-head from the script:\n%s", out)
	}
	if got := strings.TrimSpace(d.stateFile("test-sha")); got != head {
		t.Errorf("deployed sha = %q, want %q", got, head)
	}
	if !strings.Contains(out, "no previously deployed commit recorded") {
		t.Errorf("first deploy has no range:\n%s", out)
	}

	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 first thing, hashes with SHA-256")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("fix: second\n\nPROJ-2\nOTHER-5\nPROJ-3\nPROJ-4\nPROJ-5\nPROJ-6\nPROJ-7")
	out = d.mustGraft("deploy", "test")
	if !strings.Contains(d.stateFile("test-run"), "prev="+head) {
		t.Errorf("previous sha not passed:\n%s", d.stateFile("test-run"))
	}
	comments, moved := d.jira.snapshot()
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range comments {
			if !yield(k) {
				return
			}
		}
	})
	// PROJ-2 is done: its work shipped, so it learns of it and stays put.
	if !slices.Equal(keys, []string{"PROJ-1", "PROJ-2", "PROJ-5", "PROJ-6"}) {
		t.Errorf("commented keys = %v\n%s", keys, out)
	}
	if c := comments["PROJ-1"]; len(c) != 1 || !strings.HasPrefix(c[0], "Deployed to test, version 1.0.3, commit ") {
		t.Errorf("comment = %v", c)
	}
	if !slices.Equal(moved, []string{"PROJ-1"}) {
		t.Errorf("moved = %v (PROJ-2 is done, PROJ-5 is already in Testing, PROJ-6 is paused)", moved)
	}
	for _, want := range []string{
		"PROJ-6 stays Paused: release_notes.transitions move only from In Progress",
		"PROJ-7 left alone: it is Blocked",
		"PROJ-3 left alone: assigned to Colleague colleague and never assigned to the owner",
		"PROJ-4 left alone: it is To Do",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

func TestDeployJiraFailureRefusesTest(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 x")
	d.jira.setFailing()
	out, code := d.graft("", "deploy", "test")
	if code == 0 || !strings.Contains(out, "cannot check Original estimate") || !strings.Contains(out, "http 500") || strings.TrimSpace(d.stateFile("test-sha")) == d.git("rev-parse", "HEAD") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// TestDeployReleaseNotesSkipReverts: a revert takes its item's work out, so
// neither it nor a commit it reverts in the same deploy posts a release note;
// an item another commit names still gets one.
func TestDeployReleaseNotesSkipReverts(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 first thing")
	d.mustGraft("deploy", "test")
	revert := func(subject string) {
		t.Helper()
		sha := d.git("rev-parse", "HEAD")
		d.git("revert", "--no-commit", "HEAD")
		d.git("revert", "--quit")
		d.mustFixtureCommit("Revert \"" + subject + "\"\n\nThis reverts commit " + sha + ".")
	}
	revert("feat: PROJ-1 first thing")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: PROJ-5 then taken out")
	revert("feat: PROJ-5 then taken out")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("feat: PROJ-6 stays")
	out := d.mustGraft("deploy", "test")
	comments, _ := d.jira.snapshot()
	if len(comments["PROJ-1"]) != 1 || len(comments["PROJ-5"]) != 0 || len(comments["PROJ-6"]) != 1 {
		t.Errorf("comments = %v\n%s", comments, out)
	}
	for _, key := range []string{"PROJ-1", "PROJ-5"} {
		if want := "release note for " + key + " not posted: this deploy only takes its work out"; !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

// TestDeployReleaseNotesSkipQuietCommits: an item whose commits in the deploy
// are docs, test, style or ci only changes nothing on the target, so it gets
// no release note and stays where it is; one with any other commit gets both.
func TestDeployReleaseNotesSkipQuietCommits(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("docs(api): PROJ-1 comment reworded")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("test: PROJ-1 one more case")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("docs: PROJ-6 comment reworded")
	d.write("d.txt", "d\n")
	d.mustFixtureCommit("fix(api)!: PROJ-6 real fix")
	// A merge brings what its branch's commits do, whatever its subject says.
	trunk := d.git("rev-parse", "--abbrev-ref", "HEAD")
	d.git("switch", "-q", "-c", "feature/PROJ-5-docs")
	d.write("e.txt", "e\n")
	d.mustFixtureCommit("docs: PROJ-5 comment reworded")
	d.git("switch", "-q", trunk)
	d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge branch 'feature/PROJ-5-docs'", "feature/PROJ-5-docs")
	// A branch whose name alone carries the key, its commits keyless.
	d.jira.statuses["PROJ-9"] = "In Progress"
	d.git("switch", "-q", "-c", "feature/PROJ-9-docs")
	d.write("f.txt", "f\n")
	d.git("add", "-A")
	d.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "docs: comment reworded")
	d.git("switch", "-q", trunk)
	d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge branch 'feature/PROJ-9-docs'", "feature/PROJ-9-docs")
	d.jira.statuses["PROJ-10"] = "Testing"
	d.git("switch", "-q", "-c", "feature/PROJ-10-fix")
	d.write("g.txt", "g\n")
	d.git("add", "-A")
	d.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "fix: real fix")
	d.git("switch", "-q", trunk)
	d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge branch 'feature/PROJ-10-fix'", "feature/PROJ-10-fix")
	d.git("push", "-q", "origin", trunk)
	out := d.mustGraft("deploy", "test")
	comments, moved := d.jira.snapshot()
	if len(comments["PROJ-1"]) != 0 || len(comments["PROJ-5"]) != 0 || len(comments["PROJ-9"]) != 0 || len(comments["PROJ-6"]) != 1 || len(comments["PROJ-10"]) != 1 || len(moved) != 0 {
		t.Errorf("comments = %v, moved = %v\n%s", comments, moved, out)
	}
	for _, key := range []string{"PROJ-1", "PROJ-5", "PROJ-9"} {
		if want := "release note for " + key + " not posted, " + key + " left alone: its commits in this deploy are docs, test, style or ci only"; !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

// productVersions are the versions of PROJ: the nearest unreleased
// "Product v" one is Product v1.2.10 (id 10010).
func productVersions() []map[string]any {
	return []map[string]any{
		{"id": "10009", "name": "Product v1.2.9", "released": true, "archived": false, "releaseDate": "2026-01-01"},
		{"id": "10030", "name": "Product v1.3.0", "released": false, "archived": false, "releaseDate": "2026-12-01"},
		{"id": "10200", "name": "Product v2.0.0", "released": false, "archived": false},
		{"id": "10010", "name": "Product v1.2.10", "released": false, "archived": false, "releaseDate": "2026-11-01"},
		{"id": "10001", "name": "Other v1.0.0", "released": false, "archived": false, "releaseDate": "2026-10-01"},
		{"id": "10008", "name": "Product v1.2.8", "released": false, "archived": true, "releaseDate": "2025-12-01"},
	}
}

// deliverAllKeys deploys to target once to record a commit, then commits work
// for PROJ-1 to PROJ-7.
func (d *deployFixture) deliverAllKeys(target string) {
	d.mustGraft("deploy", target)
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("fix: second\n\nPROJ-1\nPROJ-2\nPROJ-3\nPROJ-4\nPROJ-5\nPROJ-6\nPROJ-7")
}

// failPastRetries asks for a pause longer than graft repeats a read for, so
// that it gives up at once; the repeats are internal/jira's to test.
func failPastRetries(w http.ResponseWriter, status int) {
	w.Header().Set("Retry-After", "3600")
	http.Error(w, "temporary failure", status)
}

func (j *fakeJira) setVersions(versions []map[string]any, fixVersions map[string][]string, failEdit ...string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.versions, j.fixVersions, j.failEdit = versions, fixVersions, failEdit
}

func (j *fakeJira) editsSnapshot() ([]string, int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.edits), j.versionRequests
}

func (j *fakeJira) editRequestsSnapshot() []fakeIssueEditRequest {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.editRequests)
}

func TestDeployAddsFixVersion(t *testing.T) {
	d := deployRepo(t)
	// PROJ-5 has the version already, PROJ-6 has a version of its own.
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-5": {"10010"}, "PROJ-6": {"10001"}})
	d.deliverAllKeys("uat")
	out := d.mustGraft("deploy", "uat")
	edits, requests := d.jira.editsSnapshot()
	if !slices.Equal(edits, []string{"PROJ-1 add 10010", "PROJ-6 add 10010"}) {
		t.Errorf("edits = %v\n%s", edits, out)
	}
	if requests != 1 {
		t.Errorf("versions read %d times, want once per deploy", requests)
	}
	for _, want := range []string{"fix version Product v1.2.10 added to PROJ-1", "PROJ-5 already has fix version Product v1.2.10", "PROJ-1 moved to Testing"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	d.jira.mu.Lock()
	kept := slices.Clone(d.jira.fixVersions["PROJ-6"])
	d.jira.mu.Unlock()
	if !slices.Equal(kept, []string{"10001", "10010"}) {
		t.Errorf("PROJ-6 fix versions = %v, its own one must stay", kept)
	}

	// The next deploy finds the version on PROJ-1 and asks for no edit.
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("fix: PROJ-1 third")
	out = d.mustGraft("deploy", "uat")
	if edits, _ := d.jira.editsSnapshot(); len(edits) != 2 {
		t.Errorf("edits after the second deploy = %v\n%s", edits, out)
	}
	if !strings.Contains(out, "PROJ-1 already has fix version Product v1.2.10") {
		t.Errorf("second deploy:\n%s", out)
	}
}

func TestDeployFixVersionFailureFailsTheDeploy(t *testing.T) {
	tie := append(productVersions(), map[string]any{"id": "10011", "name": "Product v1.2.11", "released": false, "archived": false, "releaseDate": "2026-11-01"})
	cases := []struct {
		name     string
		versions []map[string]any
		failEdit []string
		outage   bool
		unset    string
		want     []string
	}{
		{
			name:     "no version",
			versions: []map[string]any{productVersions()[0], productVersions()[4]},
			unset:    "PROJ-1, PROJ-5, PROJ-6",
			want:     []string{"PROJ-1: fix version NOT SET: ", `no unreleased version of PROJ starts with "Product v" (unreleased: Other v1.0.0)`, "PROJ-6: fix version NOT SET: "},
		},
		{
			name:     "tie",
			versions: tie,
			unset:    "PROJ-1, PROJ-5, PROJ-6",
			want:     []string{"PROJ-5: fix version NOT SET: ", "share the nearest release date 2026-11-01: Product v1.2.10, Product v1.2.11"},
		},
		{
			name:     "edit refused",
			versions: productVersions(),
			failEdit: []string{"PROJ-6"},
			unset:    "PROJ-6",
			want:     []string{"PROJ-6: fix version NOT SET: ", "http 400", "fix version Product v1.2.10 added to PROJ-1"},
		},
		{
			name:     "outage",
			versions: productVersions(),
			outage:   true,
			unset:    "PROJ-1, PROJ-2, PROJ-3, PROJ-4, PROJ-5, PROJ-6, PROJ-7",
			want:     []string{"PROJ-7: fix version NOT SET: ", "http 500"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := deployRepo(t)
			d.jira.setVersions(c.versions, map[string][]string{}, c.failEdit...)
			d.deliverAllKeys("uat")
			if c.outage {
				d.jira.setFailing()
			}
			out, code := d.graft("", "deploy", "uat")
			if code == 0 {
				t.Errorf("exit 0:\n%s", out)
			}
			want := append(slices.Clone(c.want), "but the fix version is not set on "+c.unset+" (see above)")
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q:\n%s", w, out)
				}
			}
			// The release is live all the same: recorded and noted.
			if got := strings.TrimSpace(d.stateFile("uat-sha")); got != d.git("rev-parse", "HEAD") {
				t.Errorf("deployed sha = %q", got)
			}
			if comments, _ := d.jira.snapshot(); !c.outage && len(comments["PROJ-1"]) != 1 {
				t.Errorf("PROJ-1 comments = %v", comments["PROJ-1"])
			}
		})
	}
}

func (j *fakeJira) setApprovers(approvers map[string][]string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.approvers = approvers
}

// TestDeployFixVersionPassesOverApproved: once anybody approves the nearest
// version, its items are fixed and a later deploy notes into the next one.
func TestDeployFixVersionPassesOverApproved(t *testing.T) {
	d := deployRepo(t)
	d.jira.setVersions(productVersions(), map[string][]string{})
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "PENDING"}, "10030": {"PENDING"}})
	d.deliverAllKeys("uat")
	out := d.mustGraft("deploy", "uat")
	edits, _ := d.jira.editsSnapshot()
	if !slices.Equal(edits, []string{"PROJ-1 add 10030", "PROJ-5 add 10030", "PROJ-6 add 10030"}) {
		t.Errorf("edits = %v\n%s", edits, out)
	}
	if !strings.Contains(out, "Product v1.2.10 is being approved: no item joins it") {
		t.Errorf("no word about the approved version:\n%s", out)
	}

	// Every dated version approved, the undated one too: nothing to pick.
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED"}, "10030": {"APPROVED"}, "10200": {"APPROVED"}})
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("fix: PROJ-1 third")
	out, code := d.graft("", "deploy", "uat")
	if code == 0 || !strings.Contains(out, `every unreleased version of PROJ starting with "Product v" is being approved`) {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// TestDeployApprovedReleaseSubtaskByParentVersion: a subtask with no version
// of its own goes out when its parent is in an approved version, and not when
// the parent's version still waits for an approval.
func TestDeployApprovedReleaseSubtaskByParentVersion(t *testing.T) {
	d := deployRepo(t)
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-30": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "PENDING"}})
	d.jira.mu.Lock()
	d.jira.parents = map[string]string{"PROJ-31": "PROJ-30"}
	d.jira.statuses["PROJ-31"] = "Done"
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "--unapproved", "live")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-31 part of the whole")
	if out, code := d.graft("", "deploy", "live"); code == 0 || !strings.Contains(out, `PROJ-31 goes out with its parent PROJ-30, which is not in an approved "Product v" version`) {
		t.Fatalf("the parent's version is not approved yet: exit %d\n%s", code, out)
	}
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	if out := d.mustGraft("deploy", "live"); !strings.Contains(out, "approved release: 1 commits since") {
		t.Errorf("the subtask goes out by its parent's version:\n%s", out)
	}
}

// TestDeployApprovedRelease: a target with approved_release lets out only
// commits whose items are in a version every approver approved.
func TestDeployApprovedRelease(t *testing.T) {
	d := deployRepo(t)
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-1": {"10010"}, "PROJ-5": {"10030"}, "PROJ-6": {"10001"}})
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}, "10030": {"APPROVED", "PENDING"}, "10001": {"APPROVED"}})

	out, code := d.graft("", "deploy", "live")
	if code == 0 || !strings.Contains(out, "no deployed commit recorded, what goes out is unknown") {
		t.Errorf("first deploy without a recorded commit: exit %d\n%s", code, out)
	}
	out = d.mustGraft("deploy", "--unapproved", "live")
	if !strings.Contains(out, "approved release collection failed (--unapproved)") {
		t.Errorf("--unapproved:\n%s", out)
	}
	deployed := d.git("rev-parse", "HEAD")

	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 approved thing")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("fix: PROJ-5 half approved")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("fix: PROJ-6 in another product")
	d.write("d.txt", "d\n")
	d.mustFixtureCommit("chore: tidy up")
	d.write("e.txt", "e\n")
	d.mustFixtureCommit("revert: PROJ-5 half approved")
	d.write("docs/guide with space.md", "g\n")
	d.write("NOTES.md", "n\n")
	d.mustFixtureCommit("docs: the guide")
	d.write("docs/more.md", "m\n")
	d.write("code.txt", "c\n")
	d.mustFixtureCommit("docs: PROJ-5 the guide and some code")
	out, code = d.graft("", "deploy", "live")
	if code == 0 {
		t.Fatalf("exit 0:\n%s", out)
	}
	for _, want := range []string{
		"nothing was deployed: approved release: commits outside an approved release",
		`fix: PROJ-5 half approved: PROJ-5 not in an approved "Product v" version`,
		`fix: PROJ-6 in another product: PROJ-6 not in an approved "Product v" version`,
		"chore: tidy up: names no item",
		"revert: PROJ-5 half approved: a revert, passes",
		"docs: the guide: changes only ignore_paths, passes",
		`docs: PROJ-5 the guide and some code: PROJ-5 not in an approved "Product v" version`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "feat: PROJ-1 approved thing:") {
		t.Errorf("the approved commit is listed:\n%s", out)
	}
	if got := strings.TrimSpace(d.stateFile("live-sha")); got != deployed {
		t.Errorf("deployed sha = %q, want the earlier %q", got, deployed)
	}

	// PROJ-5's version gets its last approval, PROJ-6 moves into it, the
	// chore names PROJ-1: everything goes out.
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}, "10030": {"APPROVED", "APPROVED"}})
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-1": {"10010"}, "PROJ-5": {"10030"}, "PROJ-6": {"10001", "10010"}})
	d.write("f.txt", "f\n")
	d.mustFixtureCommit("chore: PROJ-1 tidy up again")
	out, code = d.graft("", "deploy", "live")
	if code == 0 || !strings.Contains(out, "chore: tidy up: names no item") || strings.Contains(out, "PROJ-5 not in") || strings.Contains(out, "PROJ-6 not in") {
		t.Errorf("only the keyless commit stays outside: exit %d\n%s", code, out)
	}
}

// TestDeployApprovedReleaseByStatus: with statuses, a commit goes out when an
// item it names, or the parent of a subtask it names, is in one of them. A
// revert of a revert brings the work back and is checked like any commit.
func TestDeployApprovedReleaseByStatus(t *testing.T) {
	d := deployRepo(t)
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-8"] = "Ready for release"
	d.jira.statuses["PROJ-9"] = "Done"
	d.jira.parents = map[string]string{"PROJ-9": "PROJ-8"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "--unapproved", "gate")
	for i, msg := range []string{
		"feat: PROJ-8 checked work",
		"fix: PROJ-9 subtask of checked work",
		"fix: PROJ-2 follow-up of done work",
		"feat: PROJ-5 still in testing",
		"feat: PROJ-1 in progress",
		"chore: no item",
		"Revert \"feat: PROJ-5 still in testing\"",
		"Revert \"Revert \"feat: PROJ-5 still in testing\"\"",
		"Reapply \"feat: PROJ-5 still in testing\"",
	} {
		d.write("f"+strconv.Itoa(i)+".txt", msg+"\n")
		d.mustFixtureCommit(msg)
	}
	out, code := d.graft("", "deploy", "gate")
	if code == 0 {
		t.Fatalf("exit 0:\n%s", out)
	}
	for _, want := range []string{
		"commits outside an approved release",
		"feat: PROJ-5 still in testing: PROJ-5 is Testing, not Ready for release or Done",
		"feat: PROJ-1 in progress: PROJ-1 is In Progress, not Ready for release or Done",
		"chore: no item: names no item",
		`Revert "Revert "feat: PROJ-5 still in testing"": PROJ-5 is Testing`,
		`Reapply "feat: PROJ-5 still in testing": PROJ-5 is Testing`,
		`Revert "feat: PROJ-5 still in testing": a revert, passes`,
		"fix: PROJ-2 follow-up of done work: PROJ-2 is Done, passes",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	for _, passing := range []string{"feat: PROJ-8 checked work:", "fix: PROJ-9 subtask of checked work:"} {
		if strings.Contains(out, passing) {
			t.Errorf("approved work %q is listed:\n%s", passing, out)
		}
	}
}

func TestDeployApprovedReleaseGoesOut(t *testing.T) {
	d := deployRepo(t)
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-1": {"10010"}})
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}})
	d.mustGraft("deploy", "--unapproved", "live")
	prev := d.git("rev-parse", "HEAD")[:12]
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 approved thing")
	out := d.mustGraft("deploy", "live")
	if !strings.Contains(out, "approved release: 1 commits since "+prev+", all in Product v1.2.10") {
		t.Errorf("no summary:\n%s", out)
	}
	if got := strings.TrimSpace(d.stateFile("live-sha")); got != d.git("rev-parse", "HEAD") {
		t.Errorf("deployed sha = %q", got)
	}
}

// TestDeployApprovedReleaseAttribute: a commit whose message names no item
// goes out as a commit of the item approved_release.attribute ties it to:
// checked by status, a subtask by its parent, by an approved version, and
// noted on the item. An attribution the repository contradicts stops graft
// check and the deploy.
func TestDeployApprovedReleaseAttribute(t *testing.T) {
	d := deployRepo(t)
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-8"] = "Ready for release"
	d.jira.statuses["PROJ-9"] = "In Progress"
	d.jira.mu.Unlock()
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-1": {"10010"}, "PROJ-2": {"10010"}, "PROJ-6": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}, "10030": {"APPROVED", "PENDING"}})
	d.mustGraft("deploy", "--unapproved", "gate")
	d.mustGraft("deploy", "--unapproved", "live")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: forgot the key")
	keyless := d.git("rev-parse", "HEAD")
	if out, code := d.graft("", "deploy", "gate"); code == 0 || !strings.Contains(out, "feat: forgot the key: names no item") {
		t.Fatalf("the keyless commit: exit %d\n%s", code, out)
	}

	attribute := func(gateItem, liveItem string) {
		cfg := strings.Replace(d.read(".graft.yaml"), "approved_release: {statuses: [Ready for release, Done]}",
			"approved_release: {statuses: [Ready for release, Done], attribute: [{commit: "+keyless+", item: "+gateItem+", reason: key left out}]}\n      release_notes: {}", 1)
		cfg = strings.Replace(cfg, `ignore_paths: ["docs/**", "*.md"]}`,
			`ignore_paths: ["docs/**", "*.md"], attribute: [{commit: `+keyless+`, item: `+liveItem+`, reason: "key left out, see PROJ-1"}]}`, 1)
		d.write(".graft.yaml", cfg)
	}
	attribute("PROJ-9", "PROJ-6")
	d.write("docs/attribute.md", "x\n")
	d.mustFixtureCommit("docs: PROJ-2 attribute the keyless commit")
	out, code := d.graft("", "deploy", "gate")
	if code == 0 || !strings.Contains(out, "feat: forgot the key: attributed to PROJ-9: key left out") ||
		!strings.Contains(out, "feat: forgot the key: PROJ-9 is In Progress, not Ready for release or Done") {
		t.Fatalf("attributed to an unchecked item: exit %d\n%s", code, out)
	}
	if out, code := d.graft("", "deploy", "live"); code == 0 || !strings.Contains(out, `feat: forgot the key: PROJ-6 not in an approved "Product v" version`) {
		t.Fatalf("attributed to an unapproved version: exit %d\n%s", code, out)
	}

	// A subtask goes out by its parent, a version item by its approvals; the
	// release note goes to the item.
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-9"] = "Done"
	d.jira.parents = map[string]string{"PROJ-9": "PROJ-8"}
	d.jira.mu.Unlock()
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}, "10030": {"APPROVED", "APPROVED"}})
	out = d.mustGraft("deploy", "gate")
	if !strings.Contains(out, "approved release: 2 commits since") {
		t.Errorf("the attributed commit goes out:\n%s", out)
	}
	out = d.mustGraft("deploy", "live")
	if !strings.Contains(out, "all in Product v1.2.10, Product v1.3.0") {
		t.Errorf("the attributed commit goes out by its version:\n%s", out)
	}
	comments, _ := d.jira.snapshot()
	if !slices.ContainsFunc(comments["PROJ-9"], func(c string) bool { return strings.Contains(c, "Deployed to gate") }) {
		t.Errorf("no notes on the attributed items: %v", comments)
	}

	// The repository contradicts an attribution: the commit is unknown, or
	// it names the item already.
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: PROJ-8 named")
	named := d.git("rev-parse", "HEAD")
	unknown := strings.Repeat("ab", 20)
	attributed := d.read(".graft.yaml")
	cfg := strings.Replace(attributed, keyless+", item: PROJ-9", named+", item: PROJ-8", 1)
	d.write(".graft.yaml", strings.Replace(cfg, keyless+", item: PROJ-6", unknown+", item: PROJ-6", 1))
	for _, args := range [][]string{{"check"}, {"deploy", "gate"}} {
		out, code := d.graft("", args...)
		if code == 0 ||
			!strings.Contains(out, "deploy.targets.gate.approved_release.attribute[0]: commit "+named[:12]+` "feat: PROJ-8 named" names PROJ-8 already: the attribution changes nothing`) ||
			!strings.Contains(out, "deploy.targets.live.approved_release.attribute[0]: commit "+unknown+" is not in this repository (git fetch?)") {
			t.Errorf("%v: exit %d\n%s", args, code, out)
		}
	}

	// A commit naming the wrong item goes out as the item it is attributed to.
	d.write(".graft.yaml", strings.Replace(attributed, keyless+", item: PROJ-9", named+", item: PROJ-9", 1))
	d.mustFixtureCommit("docs: PROJ-2 attribute the named commit")
	before, _ := d.jira.snapshot()
	out = d.mustGraft("deploy", "gate")
	if !strings.Contains(out, `feat: PROJ-8 named: attributed to PROJ-9 instead of PROJ-8: key left out`) {
		t.Errorf("the named commit goes out as PROJ-9:\n%s", out)
	}
	after, _ := d.jira.snapshot()
	if len(after["PROJ-9"]) != len(before["PROJ-9"])+1 || len(after["PROJ-8"]) != len(before["PROJ-8"]) {
		t.Errorf("the note goes to PROJ-9 alone: before %v, after %v\n%s", before, after, out)
	}

	// Its revert, quoting the message, takes out the work of PROJ-9 too.
	d.git("rm", "-q", "b.txt")
	d.mustFixtureCommit("Revert \"feat: PROJ-8 named\"\n\nThis reverts commit " + named + ".")
	out = d.mustGraft("deploy", "gate")
	if !strings.Contains(out, "release note for PROJ-9 not posted: this deploy only takes its work out") || strings.Contains(out, "PROJ-8 not posted") {
		t.Errorf("the revert takes out PROJ-9's work:\n%s", out)
	}
}

// TestDeploySubtasksFollowParents: with subtasks, a parent that reaches a
// transition's status takes along its subtasks in that transition's from,
// the reviewer included; a subtask further on, or elsewhere, stays, and an
// item of skip_keys is left alone with its subtasks.
func TestDeploySubtasksFollowParents(t *testing.T) {
	d := deployRepo(t)
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-20": "In Progress", "PROJ-21": "In Progress", "PROJ-22": "Done", "PROJ-23": "In Progress", "PROJ-24": "In Progress",
		"PROJ-25": "Ready for release", "PROJ-30": "Ready for release", "PROJ-31": "Paused", "PROJ-32": "Ready for release", "PROJ-33": "Testing",
		"PROJ-40": "In Progress", "PROJ-41": "In Progress"})
	d.jira.assignees["PROJ-23"] = "colleague"
	d.jira.assignees["PROJ-24"] = "qa"
	d.jira.handedOver = append(d.jira.handedOver, "PROJ-24")
	d.jira.labels = map[string][]string{"PROJ-21": {"backend", "internal"}}
	d.jira.parents = map[string]string{"PROJ-21": "PROJ-20", "PROJ-22": "PROJ-20", "PROJ-23": "PROJ-20", "PROJ-24": "PROJ-20", "PROJ-25": "PROJ-20",
		"PROJ-31": "PROJ-30", "PROJ-32": "PROJ-30", "PROJ-33": "PROJ-30", "PROJ-41": "PROJ-40"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "sub")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: parent work\n\nPROJ-20\nPROJ-30\nPROJ-31\nPROJ-40")
	out := d.mustGraft("deploy", "sub")
	_, moved := d.jira.snapshot()
	slices.Sort(moved)
	if !slices.Equal(moved, []string{"PROJ-20", "PROJ-21", "PROJ-24", "PROJ-30", "PROJ-32"}) {
		t.Errorf("moved = %v\n%s", moved, out)
	}
	d.jira.mu.Lock()
	assigned := slices.Sorted(slices.Values(d.jira.assigned))
	statuses := map[string]string{}
	for _, k := range []string{"PROJ-20", "PROJ-21", "PROJ-24", "PROJ-25", "PROJ-30", "PROJ-31", "PROJ-32", "PROJ-33", "PROJ-40", "PROJ-41"} {
		statuses[k] = d.jira.statuses[k]
	}
	comments := d.jira.comments["PROJ-40"]
	d.jira.mu.Unlock()
	if !slices.Equal(assigned, []string{"PROJ-20 to qa"}) {
		t.Errorf("assigned = %v (PROJ-21 is internal, PROJ-24 is on qa already)\n%s", assigned, out)
	}
	if want := map[string]string{"PROJ-20": "Testing", "PROJ-21": "Testing", "PROJ-24": "Testing", "PROJ-25": "Ready for release",
		"PROJ-30": "Done", "PROJ-31": "Paused", "PROJ-32": "Done", "PROJ-33": "Testing", "PROJ-40": "In Progress", "PROJ-41": "In Progress"}; !maps.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
	if len(comments) > 0 {
		t.Errorf("a note on an item of skip_keys: %v", comments)
	}
	for _, want := range []string{
		"PROJ-20 moved to Testing\n",
		"PROJ-20 assigned to qa",
		"PROJ-21 moved to Testing after its parent PROJ-20\n",
		"PROJ-21 stays with its assignee: a subtask of PROJ-20",
		"PROJ-24 moved to Testing after its parent PROJ-20\n",
		"PROJ-25 stays Ready for release after its parent PROJ-20: the transition to Testing moves only from In Progress",
		"PROJ-32 moved to Done after its parent PROJ-30",
		"PROJ-33 stays Testing after its parent PROJ-30: the transition to Done moves only from Ready for release",
		"PROJ-31 stays Paused",
		"PROJ-23 left alone: assigned to Colleague colleague",
		"release note for PROJ-40 not posted, PROJ-40 left alone: release_notes.jira.skip_keys",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

// TestDeploySubtasksFollowOnlyWhenTheirCommitsAreOnTarget checks that an
// empty subtask follows its parent, while worked subtasks follow only when
// their commits are present in the deployed history.
func TestDeploySubtasksFollowOnlyWhenTheirCommitsAreOnTarget(t *testing.T) {
	d := deployRepo(t)
	subtaskWork(d)
	checkSubtasksFollowed(t, d, d.mustGraft("deploy", "sub"))
}

// subtaskWork gives the parent PROJ-10 three subtasks, all In Progress, and
// deploys them once to sub; then PROJ-11 has no commit, PROJ-12 one on a
// branch of its own besides one in the trunk, and PROJ-13 one in the trunk.
func subtaskWork(d *deployFixture) {
	d.t.Helper()
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-10": "In Progress", "PROJ-11": "In Progress", "PROJ-12": "In Progress", "PROJ-13": "In Progress"})
	d.jira.parents = map[string]string{"PROJ-11": "PROJ-10", "PROJ-12": "PROJ-10", "PROJ-13": "PROJ-10"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "sub")

	branch := strings.TrimSpace(d.git("branch", "--show-current"))
	d.git("checkout", "-b", "subtask-work")
	d.write("b.txt", "subtask work\n")
	d.mustFixtureCommit("feat: PROJ-12 work")
	d.git("push", "-q", "origin", "HEAD:refs/heads/subtask-work")
	d.git("checkout", branch)
	d.write("a.txt", "parent and landed subtask\n")
	d.mustFixtureCommit("feat: PROJ-10 parent, PROJ-12 and PROJ-13")
}

// checkSubtasksFollowed checks what subtaskWork leads to once PROJ-10 is
// delivered: PROJ-11 and PROJ-13 follow it, PROJ-12 stays and says why.
func checkSubtasksFollowed(t *testing.T, d *deployFixture, out string) {
	t.Helper()
	_, moved := d.jira.snapshot()
	slices.Sort(moved)
	if !slices.Equal(moved, []string{"PROJ-10", "PROJ-11", "PROJ-13"}) {
		t.Errorf("moved = %v, want parent, empty subtask and landed subtask\n%s", moved, out)
	}
	d.jira.mu.Lock()
	statuses := map[string]string{}
	for _, key := range []string{"PROJ-10", "PROJ-11", "PROJ-12", "PROJ-13"} {
		statuses[key] = d.jira.statuses[key]
	}
	d.jira.mu.Unlock()
	want := map[string]string{"PROJ-10": "Testing", "PROJ-11": "Testing", "PROJ-12": "In Progress", "PROJ-13": "Testing"}
	if !maps.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v\n%s", statuses, want, out)
	}
	if !strings.Contains(out, "PROJ-12 stays In Progress after its parent PROJ-10: its commits not on sub: "+strings.TrimSpace(d.git("rev-parse", "subtask-work"))[:12]+"\n") {
		t.Errorf("missing subtask commit diagnostic:\n%s", out)
	}
}

// TestDeployAssignFailureFailsTheDeploy: an item moved but left on its
// developer is reported, and the deploy exits non-zero.
func TestDeployAssignFailureFailsTheDeploy(t *testing.T) {
	d := deployRepo(t)
	d.jira.mu.Lock()
	d.jira.failAssign = []string{"PROJ-1"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "sub")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 work")
	out, code := d.graft("", "deploy", "sub")
	if code == 0 || !strings.Contains(out, "PROJ-1: assignee NOT SET: ") || !strings.Contains(out, "the assignee is not set on PROJ-1") {
		t.Errorf("exit %d\n%s", code, out)
	}
	if got := strings.TrimSpace(d.stateFile("sub-sha")); got != d.git("rev-parse", "HEAD") {
		t.Errorf("the deployed commit is not recorded: %q", got)
	}
}

func TestDeployScriptFailurePassesExitCode(t *testing.T) {
	d := deployRepo(t)
	d.env = append(d.env, "DEPLOY_EXIT=3")
	out, code := d.graft("", "deploy", "test")
	if code != 3 || !strings.Contains(out, "exit status 3") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if d.stateExists("test-sha") {
		t.Error("a failed deploy was recorded")
	}
}

func TestDeployRefusesWhenHeadMoves(t *testing.T) {
	d := deployRepo(t)
	d.env = append(d.env, "MOVE_HEAD=1")
	out, code := d.graft("", "deploy", "test")
	if code == 0 || !strings.Contains(out, "HEAD moved during the deploy") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if d.stateExists("test-sha") {
		t.Error("recorded a commit that was not the one deployed")
	}
}

// The deps and the wait for a confirmation take time: a commit made meanwhile
// was never checked, so the script does not start.
func TestDeployStopsBeforeTheScriptWhenHeadMoved(t *testing.T) {
	d := deployRepo(t)
	const deps = "tasks:\n"
	yaml := d.read(".graft.yaml")
	if !strings.Contains(yaml, deps) {
		yaml += "\n" + deps
	}
	yaml = strings.Replace(yaml, deps, deps+"  move-head:\n    run: ['git -c core.hooksPath=/dev/null commit -q --allow-empty -m moved']\n", 1)
	yaml = strings.Replace(yaml, "    test:\n", "    test:\n      deps: [move-head]\n", 1)
	d.write(".graft.yaml", yaml)
	d.mustPlainCommit("chore: a dep that commits")
	d.git("push", "-q", "origin", "HEAD")
	out, code := d.graft("", "deploy", "test")
	if code == 0 || !strings.Contains(out, "nothing was deployed: HEAD moved during the deploy") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if d.stateExists("test-version") {
		t.Errorf("the deploy script ran:\n%s", out)
	}
}

func TestDeployRequiresVersionOnRequiredTarget(t *testing.T) {
	d := deployRepo(t)
	writeFile(t, filepath.Join(d.state, "test-version"), "0.9.0\n")
	out, code := d.graft("", "deploy", "stage")
	if code == 0 || !strings.Contains(out, "test runs version 0.9.0, not 1.0.1") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	d.mustGraft("deploy", "test")
	if out := d.mustGraft("deploy", "stage"); !strings.Contains(out, "test already runs version 1.0.1") {
		t.Errorf("stage after test:\n%s", out)
	}
}

// fakeSudo puts a sudo stand-in first on PATH: it records every call and
// exits with exit, as a fingerprint accepted or refused would.
func (d *deployFixture) fakeSudo(t *testing.T, exit int) string {
	t.Helper()
	return d.fakeSudoScript(t, "exit "+strconv.Itoa(exit))
}

// fakeSudoScript is fakeSudo whose body after recording the call is script;
// $n there is the number of the call.
func (d *deployFixture) fakeSudoScript(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	writeFile(t, filepath.Join(dir, "sudo"), "#!/bin/sh\necho \"$*\" >> "+yamlQuote(calls)+"\ncase \"$*\" in -k) exit 0;; \"-n -v\") exit 1;; esac\nn=$(grep -c '^-v -p ' "+yamlQuote(calls)+" || true)\n"+script+"\n")
	if err := os.Chmod(filepath.Join(dir, "sudo"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.env = append(d.env, "PATH="+dir+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// prependSetuidSudo makes the real setuid sudo visible through PATH, following
// the symlink just as RefusedSudo does when it inspects the binary.
func prependSetuidSudo(t *testing.T, d *deployFixture) string {
	t.Helper()
	real := testsudo.Setuid(t)
	dir := t.TempDir()
	if err := os.Symlink(real, filepath.Join(dir, "sudo")); err != nil {
		t.Fatal(err)
	}
	d.env = append(d.env, "PATH="+dir+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// Without a terminal sudo can still confirm without typing (a fingerprint,
// cached credentials): the deploy goes on.
func TestDeployConfirmWithoutTerminalBySudo(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudo(t, 0)
	out := d.mustGraft("deploy", "prod")
	if !strings.Contains(out, "no terminal, touch the fingerprint reader to confirm the deploy to prod") {
		t.Errorf("no hint about the confirmation:\n%s", out)
	}
	if !d.stateExists("prod-run") {
		t.Error("prod deploy did not run after sudo confirmed it")
	}
	if got := readFile(t, calls); !strings.HasPrefix(got, "-k\n-n -v\n-v -p ") {
		t.Errorf("sudo calls: %q", got)
	}
}

// Without a terminal a fingerprint reader that refused (no finger in time) is
// asked again, and the deploy goes on once it accepts.
func TestDeployConfirmWithoutTerminalAsksTheReaderAgain(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudoScript(t, `if [ "$n" -lt 3 ]; then echo "Verification timed out"; exit 1; fi`)
	out := d.mustGraft("deploy", "prod")
	for _, want := range []string{"fingerprint attempt 1 refused, asking again", "fingerprint attempt 2 refused, asking again"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if !d.stateExists("prod-run") {
		t.Error("prod deploy did not run after the reader accepted")
	}
	if got := strings.Count(readFile(t, calls), "\n"); got != 5 {
		t.Errorf("sudo asked %d times, want 5", got)
	}
}

func TestDeployFingerprintAttemptLimit(t *testing.T) {
	for _, accept := range []bool{false, true} {
		name := "refused"
		if accept {
			name = "accepted on tenth"
		}
		t.Run(name, func(t *testing.T) {
			d := deployRepo(t)
			d.mustGraft("deploy", "test")
			script := `if [ "$n" -le 10 ]; then echo "Verification timed out"; exit 1; fi; exit 0`
			if accept {
				script = `if [ "$n" -lt 10 ]; then echo "Verification timed out"; exit 1; fi; exit 0`
			}
			calls := d.fakeSudoScript(t, script)
			out, code := d.graft("", "deploy", "prod")
			if (code == 0) != accept {
				t.Errorf("exit %d, accepted = %v:\n%s", code, accept, out)
			}
			if got := strings.Count(readFile(t, calls), "-v -p "); got != 10 {
				t.Errorf("reader requests = %d, want 10", got)
			}
			if got := d.stateExists("prod-run"); got != accept {
				t.Errorf("deploy script ran = %v, want %v", got, accept)
			}
			if !accept && (!strings.Contains(out, "10") || !strings.Contains(out, "until the user")) {
				t.Errorf("missing limit or instruction to wait for the user:\n%s", out)
			}
		})
	}
}

func TestDeployConfirmWithoutTerminalAsksAgainForRefusalOnStderr(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudoScript(t, `if [ "$n" -lt 3 ]; then echo "Failed to match fingerprint" >&2; exit 1; fi`)
	out := d.mustGraft("deploy", "prod")
	for _, want := range []string{"fingerprint attempt 1 refused, asking again", "fingerprint attempt 2 refused, asking again"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if !d.stateExists("prod-run") {
		t.Error("prod deploy did not run after the reader accepted")
	}
	if got := strings.Count(readFile(t, calls), "\n"); got != 5 {
		t.Errorf("sudo asked %d times, want 5", got)
	}
}

// A sudo refusal without a terminal that did not come from the fingerprint
// reader ends the deploy after one attempt: asking again where nobody can type
// would wait forever.
func TestDeployConfirmWithoutTerminalRefused(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudo(t, 1)
	out, code := d.graft("", "deploy", "prod")
	if code == 0 || !strings.Contains(out, "deploying to prod was not confirmed") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if d.stateExists("prod-run") {
		t.Error("prod deploy ran without confirmation")
	}
	if got := strings.Count(readFile(t, calls), "\n"); got != 3 {
		t.Errorf("sudo asked %d times, want 3", got)
	}
}

// fakeFprintdList shadows fprintd-list, next to the fake sudo whose calls file
// is calls: the tests never reach a real fingerprint reader.
func (d *deployFixture) fakeFprintdList(t *testing.T, calls, script string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(calls), "fprintd-list")
	writeFile(t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// sudoNotAskedReader is what the real sudo prints without a terminal when PAM
// did not get an answer from the reader, on a first call; the second passes.
const sudoNotAskedReader = `if [ "$n" -eq 1 ]; then echo 'sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper' >&2; exit 1; fi`

// Another sudo holding the reader: this one is not asked, the deploy waits for
// the reader instead of failing.
func TestDeployConfirmWaitsForABusyReader(t *testing.T) {
	skipWaitInShort(t)
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudoScript(t, sudoNotAskedReader)
	d.fakeFprintdList(t, calls, `echo ' - #0: right-middle-finger'`)
	out := d.mustGraft("deploy", "prod")
	if !strings.Contains(out, "the fingerprint reader looks busy (attempt 1)") {
		t.Errorf("no word about the busy reader:\n%s", out)
	}
	if !d.stateExists("prod-run") {
		t.Error("prod deploy did not run after the reader was free")
	}
	if got := strings.Count(readFile(t, calls), "\n"); got != 4 {
		t.Errorf("sudo asked %d times, want 4", got)
	}
}

// The same sudo output with no reader: refused at once, with the reason.
func TestDeployConfirmNoReaderRefusedAtOnce(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	calls := d.fakeSudoScript(t, sudoNotAskedReader)
	d.fakeFprintdList(t, calls, "echo 'No devices available'; exit 1")
	out, code := d.graft("", "deploy", "prod")
	if code == 0 || !strings.Contains(out, "the fingerprint reader did not answer (fprintd-list: exit status 1: No devices available)") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if d.stateExists("prod-run") {
		t.Error("prod deploy ran without confirmation")
	}
	if got := strings.Count(readFile(t, calls), "\n"); got != 3 {
		t.Errorf("sudo asked %d times, want 3", got)
	}
}

func TestDeployStatusAndLogs(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	out := d.mustGraft("deploy", "status", "test")
	subject := d.git("log", "-1", "--format=%h %s (%cs)")
	if !strings.Contains(out, "graft: deployed "+subject+"\ntest runs\n1.0.1") {
		t.Errorf("status:\n%s", out)
	}
	// A recorded commit the local repository does not have.
	if err := os.WriteFile(filepath.Join(d.state, "test-sha"), []byte(strings.Repeat("ab", 20)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := d.mustGraft("deploy", "status", "test"); !strings.Contains(out, "deployed abababababab, not in the local repository") {
		t.Errorf("status with an unknown commit:\n%s", out)
	}
	out = d.mustGraft("deploy", "logs", "test", "--lines", "3", "--grep", "error")
	if out != "error one\nerror two\n" {
		t.Errorf("logs: %q", out)
	}
	if out := d.mustGraft("deploy", "logs", "test", "--grep", "nothing-like-this"); !strings.Contains(out, "no lines match") {
		t.Errorf("no match:\n%s", out)
	}
	if out, code := d.graft("", "deploy", "status", "stage"); code == 0 || !strings.Contains(out, "neither status nor deployed_sha is configured") {
		t.Errorf("unconfigured status: %d\n%s", code, out)
	}
	if out, code := d.graft("", "deploy", "nowhere"); code == 0 || !strings.Contains(out, "unknown deploy target") {
		t.Errorf("unknown target: %d\n%s", code, out)
	}
}

func TestDeployKeysAndCommandArguments(t *testing.T) {
	state := t.TempDir()
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
envs:
  local: {}
dotenv_sets:
  ship: [SHIP_HOST, 'SHIP_PORT?']
deploy:
  remote: origin
  targets:
    box:
      env: local
      run: [sh, deploy.sh]
      dotenv_sets: [ship]
      dotenv: [SHIP_TOKEN]
      status: [sh, -c, 'echo "status $*"', sh, '{args}']
      logs: echo logs {lines} app-{args}
`,
		".gitignore": ".env\n",
		"deploy.sh":  `echo "host=$SHIP_HOST port=${SHIP_PORT-unset} token=$SHIP_TOKEN other=${OTHER-unset}" > ` + filepath.Join(state, "out") + "\n",
	}, "origin")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")

	f.write(".env", "SHIP_HOST=h\nOTHER=o\n")
	out, code := f.graft("", "deploy", "box")
	if code != 1 || !strings.Contains(out, "deploy box: nothing was done, missing:") || !strings.Contains(out, "SHIP_TOKEN is not set") {
		t.Errorf("missing key: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(state, "out")); !os.IsNotExist(err) {
		t.Errorf("the script ran: %v", err)
	}

	f.write(".env", "SHIP_HOST=h\nSHIP_TOKEN=t\nOTHER=o\n")
	f.mustGraft("deploy", "box")
	if got, _ := os.ReadFile(filepath.Join(state, "out")); string(got) != "host=h port=unset token=t other=unset\n" {
		t.Errorf("script env: %q", got)
	}

	if out := f.mustGraft("deploy", "status", "box", "--", "a b", "c$d"); out != "status a b c$d\n" {
		t.Errorf("status: %q", out)
	}
	if out := f.mustGraft("deploy", "logs", "box", "--lines", "7", "--", "blue"); out != "logs 7 app-blue\n" {
		t.Errorf("logs: %q", out)
	}
	if out, code := f.graft("", "deploy", "logs", "box", "--", "blue", "green"); code != 1 || !strings.Contains(out, "takes exactly one argument, got 2") {
		t.Errorf("two args in a word: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "deploy", "check-head", "--", "x"); code != 2 {
		t.Errorf("check-head with args: exit %d\n%s", code, out)
	}
}

func TestDeploySharesTaskConfirmation(t *testing.T) {
	state := t.TempDir()
	order := filepath.Join(state, "order")
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "sudo"), `#!/bin/sh
echo "$*" >> `+yamlQuote(filepath.Join(state, "calls"))+`
case "$*" in
 -k) exit 0 ;;
 "-n -v") exit 1 ;;
 -v\ -p\ *) echo confirm >> `+yamlQuote(order)+`; exit 0 ;;
esac
exit 1
`)
	if err := os.Chmod(filepath.Join(bin, "sudo"), 0755); err != nil {
		t.Fatal(err)
	}
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
envs: {local: {}}
tasks:
  first:
    run: [` + helperStep("append", order, "dep") + `]
  protected:
    deps: [first]
    confirm: sudo
    run: [` + helperStep("append", order, "task") + `]
  next:
    confirm: sudo
    run: [` + helperStep("append", order, "next") + `]
deploy:
  remote: origin
  targets:
    prod:
      env: local
      deps: [protected, next]
      confirm: sudo
      run: [sh, deploy.sh]
`,
		"deploy.sh": "echo deploy >> " + yamlQuote(order) + "\n",
	}, "origin")
	f.env = append(f.env, "PATH="+bin+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	out := f.mustGraft("deploy", "prod")
	if !strings.Contains(out, "confirm task protected") {
		t.Fatalf("confirmation prompt: %s", out)
	}
	if got := readFile(t, order); got != "dep\nconfirm\ntask\nnext\ndeploy\n" {
		t.Fatalf("order %q", got)
	}
	if got := readFile(t, filepath.Join(state, "calls")); strings.Count(got, "-k\n") != 1 || strings.Count(got, "-v -p ") != 1 {
		t.Fatalf("sudo calls %q", got)
	}
}

func TestDeployRunsDepsFirst(t *testing.T) {
	state := t.TempDir()
	out := filepath.Join(state, "out")
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
envs:
  local: {}
test_db:
  image: postgres:18-alpine
  container: graft-never-created
  port: 1
  database: app_test
  user: app
  password: app
tasks:
  lint:
    run: [` + helperStep("append", out, "lint") + `]
  dbsmoke:
    deps: [lint]
    test_db: true
    run: [` + helperStep("env", out, "TEST_DB_DSN") + `]
  broken:
    run: [` + helperStep("fail") + `]
  keyed:
    dotenv: [NEED_KEY]
    run: [` + helperStep("append", out, "keyed") + `]
deploy:
  remote: origin
  targets:
    staging:
      env: local
      deps: [lint, dbsmoke]
      run: [sh, deploy.sh]
    production:
      env: local
      deps: [lint, broken]
      run: [sh, deploy.sh]
    keyed:
      env: local
      deps: [lint, keyed]
      run: [sh, deploy.sh]
`,
		"deploy.sh": `echo "deploy $GRAFT_DEPLOY_TARGET" >> ` + out + "\n",
	}, "origin")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	// A DSN already in the environment (a CI service container) spares the
	// docker container; the dep must still receive it.
	dsn := "postgres://app:app@127.0.0.1:5432/app_test"
	f.env = append(f.env, "TEST_DB_DSN="+dsn)

	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("deploy", "staging")
	if got := readFile(t, out); got != "lint\nTEST_DB_DSN="+dsn+"\ndeploy staging\n" {
		t.Errorf("staging ran:\n%s", got)
	}
	// The deploy's line holds its deps, whose lines name it; its breakdown
	// shows them beside the script.
	in := map[string]string{}
	for _, l := range readStats(t, filepath.Join(cache, "graft", "stats.jsonl")) {
		if l.Kind == "task" {
			in[l.Task] = l.In
		}
	}
	if in["lint"] != "deploy staging" || in["dbsmoke"] != "deploy staging" || in["deploy staging"] != "" {
		t.Errorf("the tasks ran in: %v", in)
	}
	rows := strings.Join(strings.Fields(f.mustGraft("stats", "--task", "deploy staging")), " ")
	for _, want := range []string{"(task) 1 ", "sh deploy.sh 1 ", "task lint 1 ", "task dbsmoke 1 "} {
		if !strings.Contains(rows, want) {
			t.Errorf("the breakdown lacks %q:\n%s", want, rows)
		}
	}

	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	got, code := f.graft("", "deploy", "production")
	if code == 0 || !strings.Contains(got, "task broken failed") {
		t.Errorf("failing dep: exit %d\n%s", code, got)
	}
	if ran := readFile(t, out); ran != "lint\n" {
		t.Errorf("after a failing dep ran:\n%s", ran)
	}

	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	got, code = f.graft("", "deploy", "keyed")
	if code == 0 || !strings.Contains(got, "nothing was done, missing:") || !strings.Contains(got, "NEED_KEY is not set") {
		t.Errorf("missing dep key: exit %d\n%s", code, got)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("something ran before the missing key was reported: %v", err)
	}
}

func TestDeployRequiresBeforeDeps(t *testing.T) {
	state := t.TempDir()
	out := filepath.Join(state, "out")
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: file}
envs:
  local: {}
tasks:
  lint:
    run: [` + helperStep("append", out, "lint") + `]
deploy:
  remote: origin
  targets:
    staging:
      env: local
      run: [sh, deploy.sh]
      version: 'cat ` + filepath.Join(state, "staging-version") + `'
    production:
      env: local
      requires: staging
      deps: [lint]
      run: [sh, deploy.sh]
`,
		"VERSION":   "1.0.0\n",
		"deploy.sh": `echo "deploy $GRAFT_DEPLOY_TARGET" >> ` + out + "\n",
	}, "origin")
	f.write("VERSION", "1.0.1\n")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	writeFile(t, filepath.Join(state, "staging-version"), "0.9.0\n")

	got, code := f.graft("", "deploy", "production")
	if code == 0 || !strings.Contains(got, "staging runs version 0.9.0, not 1.0.1") {
		t.Errorf("requires: exit %d\n%s", code, got)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a dep ran before the requires check failed: %v", err)
	}
}

// A deploy of the commit the target already runs (deployed_sha) is refused
// before deps, sudo and the script, unless --redeploy asks for it.
func TestDeployRefusesSameCommit(t *testing.T) {
	state := t.TempDir()
	out := filepath.Join(state, "out")
	sudoDir := t.TempDir()
	calls := filepath.Join(sudoDir, "calls")
	writeFile(t, filepath.Join(sudoDir, "sudo"), "#!/bin/sh\necho \"$*\" >> "+yamlQuote(calls)+"\ncase \"$*\" in -k) exit 0;; \"-n -v\") exit 1;; esac\n")
	if err := os.Chmod(filepath.Join(sudoDir, "sudo"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
envs:
  local: {}
tasks:
  lint:
    run: [` + helperStep("append", out, "lint") + `]
deploy:
  remote: origin
  targets:
    box:
      env: local
      deps: [lint]
      confirm: sudo
      deployed_sha: {path: ` + yamlQuote(filepath.Join(state, "sha")) + `}
      run: [sh, deploy.sh]
    plain:
      env: local
      deployed_sha: {path: ` + yamlQuote(filepath.Join(state, "plain-sha")) + `}
      run: [sh, deploy.sh]
    no-record:
      env: local
      deps: [lint]
      run: [sh, deploy.sh]
`,
		"deploy.sh": `echo "deploy $GRAFT_DEPLOY_TARGET" >> ` + out + "\n",
	}, "origin")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	base := f.git("rev-parse", "HEAD")
	writeFile(t, filepath.Join(state, "plain-sha"), base+"\n")
	f.env = append(f.env, "PATH="+sudoDir+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	reset := func() {
		t.Helper()
		for _, p := range []string{out, calls} {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
	}

	got, code := f.graft("", "deploy", "--redeploy", "no-record")
	if code != 1 || !strings.Contains(got, "no-record --redeploy refused") || !strings.Contains(got, "deployed commit is unknown") {
		t.Fatalf("--redeploy without deployed_sha: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: actions ran for --redeploy without deployed_sha", filepath.Base(p))
		}
	}

	f.mustGraft("deploy", "box")
	if got := readFile(t, out); got != "lint\ndeploy box\n" {
		t.Errorf("first deploy ran:\n%s", got)
	}

	reset()
	short := f.git("rev-parse", "--short=12", "HEAD")
	got, code = f.graft("", "deploy", "box")
	if code != 1 || !strings.Contains(got, "box already runs "+short+" feat: base; pass --redeploy to deploy it again") {
		t.Errorf("same commit: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: deps, sudo or the script ran for the same commit", filepath.Base(p))
		}
	}

	reset()
	short = f.git("rev-parse", "--short=12", "HEAD")
	writeFile(t, filepath.Join(state, "sha"), short+"\n")
	got, code = f.graft("", "deploy", "box")
	if code != 1 || !strings.Contains(got, "box already runs "+short+" feat: base; pass --redeploy to deploy it again") {
		t.Errorf("short SHA, same commit without --redeploy: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: deps, sudo or the script ran for the same short SHA without --redeploy", filepath.Base(p))
		}
	}

	reset()
	writeFile(t, filepath.Join(state, "sha"), strings.ToUpper(base)+"\n")
	for _, args := range [][]string{{"deploy", "check", "box"}, {"deploy", "box"}} {
		got, code = f.graft("", args...)
		if code == 0 || !strings.Contains(got, "box already runs "+short) {
			t.Errorf("uppercase full SHA, %v: exit %d\n%s", args, code, got)
		}
		reset()
	}

	f.mustGraft("deploy", "--redeploy", "box")
	if got := readFile(t, out); got != "lint\ndeploy box\n" {
		t.Errorf("--redeploy ran:\n%s", got)
	}

	reset()
	f.write("a.txt", "a\n")
	f.mustPlainCommit("fix: next")
	f.git("push", "-q", "origin", "HEAD")
	deployed := f.git("rev-parse", "--short=12", "HEAD~1")
	head := f.git("rev-parse", "--short=12", "HEAD")
	got, code = f.graft("", "deploy", "--redeploy", "box")
	if code != 1 || !strings.Contains(got, "target runs commit "+deployed) || !strings.Contains(got, "HEAD is "+head) ||
		!strings.Contains(got, "--redeploy only repeats the commit already on the target") || !strings.Contains(got, "graft deploy box` without --redeploy") {
		t.Errorf("different-commit --redeploy: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: deps, sudo or the script ran for a different-commit --redeploy", filepath.Base(p))
		}
	}
	reset()
	got, code = f.graft("", "deploy", "--redeploy", "plain")
	if code != 1 || !strings.Contains(got, "target runs commit "+deployed) || !strings.Contains(got, "HEAD is "+head) {
		t.Errorf("different-commit --redeploy without confirm: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: deps, sudo or the script ran for an unconfirmed different-commit --redeploy", filepath.Base(p))
		}
	}

	reset()
	writeFile(t, filepath.Join(state, "plain-sha"), "\n")
	got, code = f.graft("", "deploy", "--redeploy", "plain")
	if code != 1 || !strings.Contains(got, "deployed commit is unknown") || strings.Contains(got, "target runs commit ,") {
		t.Errorf("empty deployed_sha --redeploy: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: actions ran for an empty deployed_sha", filepath.Base(p))
		}
	}

	reset()
	if err := os.Remove(filepath.Join(state, "plain-sha")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(state, "plain-sha"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, code = f.graft("", "deploy", "--redeploy", "plain")
	if code != 1 || !strings.Contains(got, "cannot read deployed_sha") || !strings.Contains(got, "deployed commit is unknown") {
		t.Errorf("unreadable deployed_sha --redeploy: exit %d\n%s", code, got)
	}
	for _, p := range []string{out, calls} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists: actions ran for an unreadable deployed_sha", filepath.Base(p))
		}
	}
	if err := os.Remove(filepath.Join(state, "plain-sha")); err != nil {
		t.Fatal(err)
	}

	branch := f.git("branch", "--show-current")
	f.git("tag", "v-at-head")
	for _, ref := range []string{"HEAD", "@", "HEAD~0", branch, "origin/" + branch, "v-at-head"} {
		reset()
		writeFile(t, filepath.Join(state, "plain-sha"), ref+"\n")
		got, code = f.graft("", "deploy", "--redeploy", "plain")
		if code != 1 || !strings.Contains(got, "deployed commit is unknown") {
			t.Errorf("ref name %q --redeploy: exit %d\n%s", ref, code, got)
		}
		for _, p := range []string{out, calls} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Errorf("%s exists: actions ran for ref name %q", filepath.Base(p), ref)
			}
		}
	}
	reset()
	writeFile(t, filepath.Join(state, "plain-sha"), "0123456789abcdef0123456789abcdef01234567\n")
	got, code = f.graft("", "deploy", "--redeploy", "plain")
	if code != 1 || !strings.Contains(got, "not available in the local repository") || !strings.Contains(got, "git fetch") || strings.Contains(got, "restore a commit SHA") {
		t.Errorf("unfetched commit --redeploy: exit %d\n%s", code, got)
	}
	reset()
	f.mustGraft("deploy", "box")
	if got := readFile(t, out); got != "lint\ndeploy box\n" {
		t.Errorf("a new commit ran:\n%s", got)
	}

	// An unconfirmed target warns and still deploys a repeated commit; deploy
	// check reports the same warning without refusing.
	reset()
	f.mustGraft("deploy", "plain")
	reset()
	short = f.git("rev-parse", "--short=12", "HEAD")
	got, code = f.graft("", "deploy", "plain")
	if code != 0 || !strings.Contains(got, "plain already runs "+short+", deploying it again") {
		t.Errorf("same commit on unconfirmed target: exit %d\n%s", code, got)
	}
	if got := readFile(t, out); got != "deploy plain\n" {
		t.Errorf("unconfirmed target deploy ran:\n%s", got)
	}
	if check, checkCode := f.graft("", "deploy", "check", "plain"); checkCode != 0 ||
		!strings.Contains(check, "plain already runs "+short+", deploying it again") ||
		!strings.Contains(check, "passes its checks now") {
		t.Errorf("deploy check on same commit for unconfirmed target: exit %d\n%s", checkCode, check)
	}
	reset()
	f.mustGraft("deploy", "plain")
	if got := readFile(t, out); got != "deploy plain\n" {
		t.Errorf("plain ran:\n%s", got)
	}
}

// TestDeployCheck: graft deploy check lists every refusal of graft deploy,
// the items of the commits outside the approved release among them, and
// deploys and records nothing; with nothing to refuse it passes.
func TestDeployCheck(t *testing.T) {
	d := deployRepo(t)
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-1": {"10010"}, "PROJ-5": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10010": {"APPROVED", "APPROVED"}, "10030": {"APPROVED", "PENDING"}})
	d.mustGraft("deploy", "--unapproved", "live")
	deployed := d.git("rev-parse", "HEAD")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-1 approved thing")
	if out := d.mustGraft("deploy", "check", "live"); !strings.Contains(out, "approved release: 1 commits since") ||
		!strings.Contains(out, "graft deploy live passes its checks now") {
		t.Errorf("an approved release passes:\n%s", out)
	}
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("fix: PROJ-5 half approved")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("chore: tidy up")
	d.write("dirty.txt", "uncommitted\n")
	before := readFile(t, filepath.Join(d.state, "live-run"))

	out, code := d.graft("", "deploy", "check", "live")
	if code == 0 {
		t.Fatalf("exit 0:\n%s", out)
	}
	for _, want := range []string{
		"checking graft deploy live for ",
		"graft deploy live would refuse:",
		"- the work tree is not clean",
		`fix: PROJ-5 half approved: PROJ-5 not in an approved "Product v" version`,
		"chore: tidy up: names no item",
		"Their items:",
		"PROJ-5 Summary of PROJ-5: Testing; fix versions Product v1.3.0 (not approved by every approver)",
		"commits naming no item: tie each to its item with approved_release.attribute, or revert it",
		"would refuse, see above",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if got := strings.TrimSpace(d.stateFile("live-sha")); got != deployed {
		t.Errorf("deployed sha = %q, want the earlier %q", got, deployed)
	}
	if after := readFile(t, filepath.Join(d.state, "live-run")); after != before {
		t.Errorf("the deploy script ran:\n%s", after)
	}
}

func TestDeployCheckSummaryReadOnly(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "uat")
	d.write("summary.txt", "synthetic\n")
	d.mustFixtureCommit("feat: PROJ-1 synthetic change")
	d.jira.mu.Lock()
	d.jira.nonGET = nil
	d.jira.mu.Unlock()
	out, _ := d.graft("", "deploy", "check", "uat")
	t.Logf("synthetic check output:\n%s", out)
	for _, want := range []string{"what the deploy will do:", "release_notes:", "PROJ-1:", "In Progress → Testing", "fix_version:", "command: graft deploy uat"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	d.jira.mu.Lock()
	if len(d.jira.nonGET) != 0 {
		t.Errorf("check sent non-GET requests: %v", d.jira.nonGET)
	}
	d.jira.failAll = true
	d.jira.mu.Unlock()
	out, _ = d.graft("", "deploy", "check", "uat")
	if !strings.Contains(out, "keys not checked:") || !strings.Contains(out, "In Progress → Testing") {
		t.Errorf("offline check omitted the reason or configured rule:\n%s", out)
	}
}

func TestDeployCheckWithoutDormantDoesNotAddJiraPreviewRead(t *testing.T) {
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		return strings.Replace(cfg,
			`      release_notes: {transitions: [{from: [In Progress], to: Testing}], fix_version: {prefix: "Product v"}}`,
			`      release_notes: {transitions: [{from: [In Progress], to: Testing}], fix_version: {prefix: "Product v"}}
      approved_release: {statuses: [Ready for release]}`, 1)
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "uat")
	d.write("without-dormant.txt", "synthetic\n")
	d.mustFixtureCommit("feat: PROJ-1 ordinary work")
	d.jira.mu.Lock()
	d.jira.requests = 0
	d.jira.failAll = true
	d.jira.mu.Unlock()
	out, _ := d.graft("", "deploy", "check", "uat")
	d.jira.mu.Lock()
	requests := d.jira.requests
	d.jira.mu.Unlock()
	if requests != 2 { // approval item read and the existing release-note preview's /myself
		t.Fatalf("Jira requests = %d, want 2 without a dormant list:\n%s", requests, out)
	}
	if strings.Contains(out, "dormant status not checked") || strings.Contains(out, "ships dormant:") {
		t.Fatalf("empty dormant list changed check output:\n%s", out)
	}
}

func TestDeployVersions(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	subject := d.git("log", "-1", "--format=%h %s (%cs)")
	out := d.mustGraft("deploy", "versions")
	for _, want := range []string{
		"test (local): version 1.0.1; commit " + subject + ", at origin/" + d.git("rev-parse", "--abbrev-ref", "HEAD") + "\n",
		"live (local): version no version command; commit none recorded\n",
		"stage (local): version no version command; commit no deployed_sha\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "stage (") < strings.Index(out, "test (") {
		t.Errorf("stage requires test and comes after it:\n%s", out)
	}
	writeFile(t, filepath.Join(d.state, "test-version"), "")
	if out, code := d.graft("", "deploy", "versions"); code == 0 || !strings.Contains(out, "test (local): version unknown: the version command on local printed nothing") ||
		!strings.Contains(out, "could not read test") {
		t.Errorf("an unreadable version: exit %d\n%s", code, out)
	}
}

// TestDeployShowsWhatTheTargetRuns: before its checks, graft deploy and
// graft deploy check print the version, the commit and the branch the
// target runs, then the commits the deploy brings and those it takes back.
func TestDeployShowsWhatTheTargetRuns(t *testing.T) {
	d := deployRepo(t)
	trunk := d.git("rev-parse", "--abbrev-ref", "HEAD")

	out := d.mustGraft("deploy", "--unapproved", "live")
	if !strings.Contains(out, "live runs version no version command; commit none recorded\n") {
		t.Errorf("a first deploy:\n%s", out)
	}
	deployed := d.git("log", "-1", "--format=%h %s (%cs)")
	deployedVersion := strings.TrimSpace(d.git("show", "HEAD:VERSION"))
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: next")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: after next")
	// The commits name no item: the check refuses after the lines.
	out, _ = d.graft("", "deploy", "check", "live")
	for _, want := range []string{
		"live runs version " + deployedVersion + " by its commit; commit " + deployed + ", in origin/" + trunk + "\n",
		"deploying " + d.git("rev-parse", "--short=12", "HEAD") + " over it brings 2 commits, takes none back\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}

	// A target with a version command shows its answer, or why there is none.
	out = d.mustGraft("deploy", "test")
	if !strings.Contains(out, "test runs version unknown: reading the deployed version on local: ") {
		t.Errorf("an unreadable version:\n%s", out)
	}
	runs := d.git("log", "-1", "--format=%h %s (%cs)")
	d.git("switch", "-q", "-c", "side", "HEAD~1")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("feat: side work")
	var code int
	out, code = d.graft("", "deploy", "check", "test")
	for _, want := range []string{
		"test runs version " + strings.TrimSpace(d.stateFile("test-version")) + "; commit " + runs + ", at origin/" + trunk + "\n",
		"over it brings 1 commit and takes back 1 it runs: git log ",
		"takes back 1 deployed commits",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if code == 0 {
		t.Errorf("deploy check passed despite taking back a deployed commit:\n%s", out)
	}
}

// sweepConfig adds the target swept, whose release notes sweep.
func sweepConfig(state string, q func(string) string) string {
	return strings.Replace(deployConfig(state, q), "    gate:\n", `    swept:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: `+q("swept-sha")+`}
      release_notes: {transitions: [{from: [Ready for release], to: Done}], sweep: {}}
    gate:
`, 1)
}

// TestDeploySweep: the sweep moves to Done an item in Ready for release whose
// commits the target runs, and a parent whose subtasks are done and on it;
// it lists the items git contradicts, and leaves alone an item a commit only
// refers to.
func TestDeploySweep(t *testing.T) {
	d := newDeployFixture(t, sweepConfig)
	cache := t.TempDir()
	d.env = append(d.env, "GRAFT_NOW="+time.Now().Add(5*24*time.Hour+time.Hour).UTC().Format(time.RFC3339), "XDG_CACHE_HOME="+cache)
	trunk := d.git("branch", "--show-current")
	d.git("remote", "set-head", "origin", trunk)
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-10": "Ready for release", "PROJ-11": "Ready for release", "PROJ-12": "Done", "PROJ-13": "To Do",
		"PROJ-14": "In Progress", "PROJ-15": "Ready for release", "PROJ-16": "Done", "PROJ-20": "In Progress", "PROJ-21": "Done", "PROJ-22": "Done",
		"PROJ-60": "Paused", "PROJ-61": "Done"})
	d.jira.parents = map[string]string{"PROJ-21": "PROJ-20", "PROJ-22": "PROJ-20", "PROJ-61": "PROJ-60"}
	d.jira.mu.Unlock()
	for i, msg := range []string{"feat: PROJ-10 a", "feat: PROJ-11 b", "fix: PROJ-14 c\n\nafter PROJ-15", "feat: PROJ-13 d", "feat: PROJ-6 e",
		"feat: PROJ-21 f", "chore: g\n\nPROJ-22", "feat: PROJ-61 k"} {
		d.write(fmt.Sprintf("f%d.txt", i), "x\n")
		d.mustPlainCommit(msg)
	}
	d.git("push", "-q", "origin", trunk)
	out := d.mustGraft("deploy", "swept")
	for _, want := range []string{
		"release notes skipped: no previously deployed commit recorded",
		"sweep swept: PROJ-10 would move to Done: its work of the last 30 days is on swept (commits: 1)",
		"sweep swept: PROJ-11 would move to Done",
		"sweep swept: PROJ-20 would move to Done: its subtasks are all done (2) and their work is on swept",
		"PROJ-13 is To Do, but its commits are in origin/" + trunk,
		// Paused is not in skip_statuses: in work, as far as graft knows.
		"PROJ-6 is Paused, but all its work is on swept, the newest commit 5 days old",
		"PROJ-14 is In Progress, but all its work is on swept, the newest commit 5 days old",
		"PROJ-60 is Paused, but its subtasks are all done (1) and their work is on swept",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "PROJ-15") {
		t.Errorf("an item a commit only refers to:\n%s", out)
	}
	if _, moved := d.jira.snapshot(); len(moved) > 0 {
		t.Errorf("moved without apply: %v", moved)
	}

	// PROJ-11 gets a commit the target does not run.
	d.git("switch", "-q", "-c", "feature/x")
	d.write("g1.txt", "x\n")
	d.mustPlainCommit("feat: PROJ-11 more")
	d.write("g2.txt", "x\n")
	d.mustPlainCommit("fix: PROJ-12 x")
	d.git("push", "-q", "-u", "origin", "HEAD")
	branchSHA := d.git("rev-parse", "HEAD")
	d.git("switch", "-q", trunk)
	d.write("h.txt", "x\n")
	d.mustPlainCommit("feat: PROJ-16 later")
	d.git("push", "-q", "origin", trunk)
	later := d.git("rev-parse", "HEAD")
	out = d.mustGraft("deploy", "sweep", "swept", "--apply")
	for _, want := range []string{
		"sweep swept: PROJ-10 moved to Done",
		"sweep swept: PROJ-20 moved to Done",
		"PROJ-12 is Done, but " + branchSHA[:12] + " is not in origin/" + trunk,
		"PROJ-16 is Done, but " + later[:12] + " is not on swept yet",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	if _, moved := d.jira.snapshot(); !slices.Equal(slices.Sorted(slices.Values(moved)), []string{"PROJ-10", "PROJ-20"}) {
		t.Errorf("moved = %v\n%s", moved, out)
	}

	// The lists-only mode runs at most once per day.
	d.write("i.txt", "x\n")
	if out := d.mustGraft("commit", "-m", "feat: PROJ-16 still later"); strings.Contains(out, "sweep swept:") {
		t.Errorf("commit ran a daily sweep:\n%s", out)
	}
	if out := d.mustGraft("tasks"); strings.Contains(out, "sweep swept:") {
		t.Errorf("lists-only sweep repeated within a day:\n%s", out)
	}

	// Enabling apply after a lists-only pass runs immediately.
	d.write(".graft.yaml", strings.Replace(d.read(".graft.yaml"), "sweep: {}", "sweep: {apply: true}", 1))
	d.write("j.txt", "x\n")
	if out := d.mustGraft("commit", "-m", "feat: PROJ-16 apply enabled .graft.yaml"); strings.Contains(out, "sweep swept:") {
		t.Errorf("commit ran a daily sweep:\n%s", out)
	}
	if out := d.mustGraft("tasks"); !strings.Contains(out, "sweep swept:") {
		t.Errorf("the first daily sweep after enabling apply did not run immediately:\n%s", out)
	}

	// Both directions of a mode change bypass the day's interval.
	d.write(".graft.yaml", strings.Replace(d.read(".graft.yaml"), "sweep: {apply: true}", "sweep: {}", 1))
	d.write("k.txt", "x\n")
	if out := d.mustGraft("commit", "-m", "feat: PROJ-16 apply disabled .graft.yaml"); strings.Contains(out, "sweep swept:") {
		t.Errorf("commit ran a daily sweep:\n%s", out)
	}
	if out := d.mustGraft("tasks"); !strings.Contains(out, "sweep swept:") {
		t.Errorf("turning apply off did not run a sweep immediately:\n%s", out)
	}
	// A deploy without apply after an apply deploy must replace the true stamp
	// with false; otherwise the next apply sweep can be skipped for a day.
	stamps, err := filepath.Glob(filepath.Join(cache, "graft", "sweep", "*"))
	if err != nil || len(stamps) != 1 {
		t.Fatalf("stamps = %v, %v", stamps, err)
	}
	if err := os.WriteFile(stamps[0], []byte("true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.mustGraft("deploy", "swept")
	d.write(".graft.yaml", strings.Replace(d.read(".graft.yaml"), "sweep: {}", "sweep: {apply: true}", 1))
	d.write("o.txt", "x\n")
	if out := d.mustGraft("commit", "-m", "feat: PROJ-16 apply after deploy .graft.yaml"); strings.Contains(out, "sweep swept:") {
		t.Errorf("commit ran a daily sweep:\n%s", out)
	}
	if out := d.mustGraft("tasks"); !strings.Contains(out, "sweep swept:") {
		t.Errorf("apply sweep was skipped after a deploy without apply:\n%s", out)
	}
	d.write("l.txt", "x\n")
	if out := d.mustGraft("commit", "-m", "feat: PROJ-16 still apply enabled"); strings.Contains(out, "sweep swept:") {
		t.Errorf("apply sweep repeated within a day after re-enabling:\n%s", out)
	}
	if out := d.mustGraft("tasks"); strings.Contains(out, "sweep swept:") {
		t.Errorf("apply sweep repeated within a day after re-enabling:\n%s", out)
	}
	stamps, err = filepath.Glob(filepath.Join(cache, "graft", "sweep", "*"))
	if err != nil || len(stamps) != 1 {
		t.Fatalf("stamps = %v, %v", stamps, err)
	}
	day := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(stamps[0], day, day); err != nil {
		t.Fatal(err)
	}
	d.write("m.txt", "x\n")
	if out := d.mustGraft("tasks"); !strings.Contains(out, "PROJ-16 is Done, but "+d.git("rev-parse", "--short=12", "HEAD")+" is not on swept yet") {
		t.Errorf("no daily sweep:\n%s", out)
	}
}

// TestDeploySweepApprovedRelease: with approved_release.prefix, the sweep
// moves an item whose work the target runs only once its version is
// approved: code deployed past the check is not a release.
func TestDeploySweepApprovedRelease(t *testing.T) {
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), `approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}`,
			`approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}
      release_notes: {transitions: [{from: [Ready for release], to: Done}], sweep: {}}`, 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
	d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-50": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "PENDING"}})
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-50"] = "Ready for release"
	d.jira.mu.Unlock()
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-50 thing")
	out := d.mustGraft("deploy", "--unapproved", "live")
	if !strings.Contains(out, `PROJ-50 stays Ready for release though its work of the last 30 days is on live (commits: 1): PROJ-50 not in an approved "Product v" version`) {
		t.Errorf("moved before its version is approved:\n%s", out)
	}
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	if out := d.mustGraft("deploy", "sweep", "live"); !strings.Contains(out, "PROJ-50 would move to Done") {
		t.Errorf("not moved once approved:\n%s", out)
	}
}

// TestDeployKeepAssigneeLabelOfParent: the commit names each parent and
// subtask as work; the labelled parent stays with its assignee, and subtasks
// stay with theirs as they move with their parents. A subtask of a standing
// item (skip_keys) moves alone and keeps its assignee by its parent's label.
func TestDeployKeepAssigneeLabelOfParent(t *testing.T) {
	d := deployRepo(t)
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-40": "In Progress", "PROJ-41": "In Progress", "PROJ-70": "In Progress", "PROJ-71": "In Progress", "PROJ-72": "In Progress", "PROJ-73": "In Progress"})
	d.jira.parents = map[string]string{"PROJ-41": "PROJ-40", "PROJ-71": "PROJ-70", "PROJ-73": "PROJ-72"}
	d.jira.labels = map[string][]string{"PROJ-40": {"internal"}, "PROJ-70": {"internal"}}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "sub")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("chore: tooling\n\nPROJ-41\nPROJ-70\nPROJ-71\nPROJ-72\nPROJ-73")
	out := d.mustGraft("deploy", "sub")
	_, moved := d.jira.snapshot()
	d.jira.mu.Lock()
	assigned := slices.Clone(d.jira.assigned)
	d.jira.mu.Unlock()
	if slices.Sort(moved); !slices.Equal(moved, []string{"PROJ-41", "PROJ-70", "PROJ-71", "PROJ-72", "PROJ-73"}) || !slices.Equal(assigned, []string{"PROJ-72 to qa"}) {
		t.Errorf("moved = %v, assigned = %v\n%s", moved, assigned, out)
	}
	for _, want := range []string{"PROJ-41 stays with its assignee: label internal of its parent PROJ-40 (keep_assignee_labels)", "PROJ-70 stays with its assignee: label internal (keep_assignee_labels)", "PROJ-71 stays with its assignee: a subtask of PROJ-70", "PROJ-73 stays with its assignee: a subtask of PROJ-72"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

// TestDeploySkipKeysSubtaskOwnCommit: skip_keys leave their item alone and
// take no subtask along by it, but a subtask a commit names by its own key
// is an item like any other: the deploy notes and moves it, and the sweep
// lists it done before the target runs its work.
func TestDeploySkipKeysSubtaskOwnCommit(t *testing.T) {
	d := newDeployFixture(t, sweepConfig)
	d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
	d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-40": "Ready for release", "PROJ-41": "Ready for release", "PROJ-43": "Done"})
	d.jira.parents = map[string]string{"PROJ-41": "PROJ-40", "PROJ-43": "PROJ-40"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "swept")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-41 part of the standing item")
	out := d.mustGraft("deploy", "swept")
	d.jira.mu.Lock()
	statuses := map[string]string{"PROJ-40": d.jira.statuses["PROJ-40"], "PROJ-41": d.jira.statuses["PROJ-41"]}
	notes := len(d.jira.comments["PROJ-41"])
	d.jira.mu.Unlock()
	if want := map[string]string{"PROJ-40": "Ready for release", "PROJ-41": "Done"}; !maps.Equal(statuses, want) || notes != 1 {
		t.Errorf("statuses = %v, want %v; notes on PROJ-41: %d\n%s", statuses, want, notes, out)
	}
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: PROJ-43 another part")
	out = d.mustGraft("deploy", "sweep", "swept")
	if !regexp.MustCompile(`PROJ-43 is Done, but [0-9a-f]+ is not on swept yet`).MatchString(out) {
		t.Errorf("PROJ-43 not listed:\n%s", out)
	}
	if !strings.Contains(out, "it lists only: pass --apply to move\n") {
		t.Errorf("no word on --apply:\n%s", out)
	}
}

// TestDeploySweepByContent: a commit the target does not run by history but
// does by content is on it: one that changes only files approved_release
// ignores, and two commits of the trunk a release branch took in one; the
// commit that took them is in the trunk by content too. A commit whose change
// the target lacks stays listed. An item whose work ships nothing to the
// target moves saying so; one whose commit ships work and docs the release
// left out is on it, and one with both kinds of commit says how many ship
// nothing.
func TestDeploySweepByContent(t *testing.T) {
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), `approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}`,
			`approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}
      release_notes: {transitions: [{from: [Ready for release], to: Done}], sweep: {}}`, 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
	trunk := d.git("branch", "--show-current")
	d.git("remote", "set-head", "origin", trunk)
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-80": "Done", "PROJ-81": "Done", "PROJ-82": "Done", "PROJ-83": "Done", "PROJ-84": "Done", "PROJ-85": "Ready for release",
		"PROJ-86": "Ready for release", "PROJ-87": "Ready for release"})
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "--unapproved", "live")
	base := d.git("rev-parse", "HEAD")
	d.write("docs/handover.md", "notes\n")
	d.mustFixtureCommit("docs: PROJ-80 handover")
	d.write("docs/tools.md", "tools\n")
	d.mustFixtureCommit("docs: PROJ-85 tools")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: PROJ-81 b")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("feat: PROJ-82 c")
	d.write("e.txt", "e\n")
	d.mustFixtureCommit("feat: PROJ-83 e")
	d.write("h.txt", "h\n")
	d.write("docs/h.md", "h\n")
	d.mustFixtureCommit("feat: PROJ-86 h with its docs")
	d.write("docs/k.md", "k\n")
	d.mustFixtureCommit("docs: PROJ-87 k")
	d.write("k.txt", "k\n")
	d.mustFixtureCommit("feat: PROJ-87 k")
	d.write("g.txt", "g\n")
	d.mustFixtureCommit("feat: PROJ-84 g")
	picked := d.git("rev-parse", "HEAD")
	d.git("switch", "-q", "-c", "release/1.0", base)
	d.write("b.txt", "b\n")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("chore: PROJ-81 and PROJ-82 to the release")
	d.write("h.txt", "h\n")
	d.write("k.txt", "k\n")
	d.mustFixtureCommit("chore: h and k to the release, without docs")
	// Taken in another shape the release needs: it names what it took.
	d.write("g.txt", "g for the release\n")
	d.mustFixtureCommit("chore: PROJ-84 to the release\n\n(cherry picked from commit " + picked[:9] + ")")
	d.mustGraft("deploy", "--unapproved", "live")

	out := d.mustGraft("deploy", "sweep", "live")
	for _, key := range []string{"PROJ-80", "PROJ-81", "PROJ-82", "PROJ-84"} {
		if strings.Contains(out, key+" is Done") {
			t.Errorf("%s listed, though live runs its work:\n%s", key, out)
		}
	}
	if !regexp.MustCompile(`PROJ-83 is Done, but [0-9a-f]+ is not on live yet`).MatchString(out) {
		t.Errorf("PROJ-83 not listed:\n%s", out)
	}
	for _, want := range []string{
		"PROJ-85 stays Ready for release though its work of the last 30 days ships nothing to live, changing only approved_release.ignore_paths (commits: 1)",
		"PROJ-86 stays Ready for release though its work of the last 30 days is on live (commits: 1)",
		"PROJ-87 stays Ready for release though its work of the last 30 days is on live, but for 1 commits that ship nothing to it, changing only approved_release.ignore_paths (commits: 2)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

func TestDeploySweepStaleRebase(t *testing.T) {
	d := newDeployFixture(t, sweepConfig)
	trunk := d.git("branch", "--show-current")
	d.git("remote", "set-head", "origin", trunk)
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-1": "Ready for release", "PROJ-2": "Ready for release"})
	d.jira.mu.Unlock()
	base := d.git("rev-parse", "HEAD")

	d.git("switch", "-q", "-c", "fix/PROJ-1-x", base)
	d.write("conflict.txt", "old first version\n")
	d.mustPlainCommit("feat: PROJ-1 first change")
	d.write("conflict.txt", "old second version\n")
	d.mustPlainCommit("fix: PROJ-1 second change")
	oldSecond := d.git("rev-parse", "HEAD")
	d.git("push", "-q", "-u", "origin", "HEAD")

	d.git("switch", "-q", "-c", "release/swept", base)
	d.write("conflict.txt", "rebased first version\n")
	d.mustPlainCommit("feat: PROJ-1 first change")
	d.write("conflict.txt", "rebased second version\n")
	d.mustPlainCommit("fix: PROJ-1 second change")
	d.git("push", "-q", "-u", "origin", "HEAD")
	d.mustGraft("deploy", "swept")

	d.git("switch", "-q", trunk)
	d.write("trunk-only.txt", "trunk\n")
	d.mustPlainCommit("feat: PROJ-2 trunk-only change")
	trunkOnly := d.git("rev-parse", "HEAD")
	d.git("push", "-q", "origin", trunk)
	// A live branch holding the commit too is named beside the stale copy,
	// not left out: the line does not tell which one to delete.
	d.git("push", "-q", "origin", strings.TrimSpace(oldSecond)+":refs/heads/release/next")
	out := d.mustGraft("deploy", "sweep", "swept")
	want := fmt.Sprintf("PROJ-1 is Ready for release, but 2 of its 4 commits are neither on swept nor in the trunk: %s is on origin/fix/PROJ-1-x, origin/release/next; a branch left from before a rebase is deleted, other work is deployed or brought in", oldSecond[:12])
	if !strings.Contains(out, want) {
		t.Errorf("no stale branch report %q:\n%s", want, out)
	}
	if strings.Contains(out, "PROJ-2") || strings.Contains(out, trunkOnly[:12]) {
		t.Errorf("trunk-only work listed for hand review:\n%s", out)
	}
	d.jira.mu.Lock()
	statuses := map[string]string{"PROJ-1": d.jira.statuses["PROJ-1"], "PROJ-2": d.jira.statuses["PROJ-2"]}
	d.jira.mu.Unlock()
	if want := map[string]string{"PROJ-1": "Ready for release", "PROJ-2": "Ready for release"}; !maps.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
}

// TestDeploySweepStatusesNoTransitionNames: with no transition from In
// Progress or Testing, an item there is judged as one in work, listed only
// when all its work is on the target and stale_days old; an item in
// skip_statuses, put aside by hand, is listed with commits in the trunk.
func TestDeploySweepStatusesNoTransitionNames(t *testing.T) {
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		c := strings.ReplaceAll(sweepConfig(state, q), "{from: [In Progress], to: Testing, assign: qa, keep_assignee_labels: [internal]}, ", "")
		return strings.ReplaceAll(c, "{transitions: [{from: [In Progress], to: Testing}]", "{transitions: [{from: [Ready for release], to: Done}]")
	})
	if c, _ := os.ReadFile(d.path(".graft.yaml")); strings.Contains(string(c), "In Progress") {
		t.Fatalf("a transition still names In Progress:\n%s", c)
	}
	d.env = append(d.env, "GRAFT_NOW="+time.Now().Add(5*24*time.Hour+time.Hour).UTC().Format(time.RFC3339), "XDG_CACHE_HOME="+t.TempDir())
	d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-90": "In Progress", "PROJ-91": "Testing", "PROJ-92": "Blocked"})
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "swept")
	d.write("a.txt", "a\n")
	d.mustFixtureCommit("feat: PROJ-90 a")
	d.write("b.txt", "b\n")
	d.mustFixtureCommit("feat: PROJ-92 b")
	d.mustGraft("deploy", "swept")
	d.write("c.txt", "c\n")
	d.mustFixtureCommit("feat: PROJ-91 c")
	out := d.mustGraft("deploy", "sweep", "swept")
	if !strings.Contains(out, "PROJ-90 is In Progress, but all its work is on swept, the newest commit 5 days old") {
		t.Errorf("PROJ-90 not listed as stale:\n%s", out)
	}
	if strings.Contains(out, "PROJ-91") {
		t.Errorf("PROJ-91 listed, though its work is not on swept:\n%s", out)
	}
	if !strings.Contains(out, "PROJ-92 is Blocked, but its commits are in ") {
		t.Errorf("PROJ-92 not listed:\n%s", out)
	}
}

// fakeTimeLayout is how Jira writes times.
const fakeTimeLayout = "2006-01-02T15:04:05.000-0700"

// listComments serves the comments of an item in one page: those people
// wrote and graft's, written by "me" just now.
func (j *fakeJira) listComments(w http.ResponseWriter, key string) {
	all := slices.Clone(j.written[key])
	for _, text := range j.comments[key] {
		all = append(all, fakeComment{author: "me", text: text, created: time.Now()})
	}
	comments := []any{}
	for _, c := range all {
		comments = append(comments, map[string]any{
			"author":  map[string]string{"accountId": c.author},
			"created": c.created.Format(fakeTimeLayout),
			"body": map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{
				"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": c.text}},
			}}},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"total": len(comments), "comments": comments})
}

// TestDeployReleaseNotesMergeOfDeployedBranch: a merge brings nothing the
// target has already run, so merging a branch deployed before posts no note.
func TestDeployReleaseNotesMergeOfDeployedBranch(t *testing.T) {
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	trunk := d.git("rev-parse", "--abbrev-ref", "HEAD")
	d.jira.statuses["PROJ-10"] = "Testing"
	d.git("switch", "-q", "-c", "feature/PROJ-10-fix")
	d.write("g.txt", "g\n")
	d.git("add", "-A")
	d.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "fix: PROJ-10 real fix")
	d.git("push", "-q", "-u", "origin", "feature/PROJ-10-fix")
	d.mustGraft("deploy", "test")
	d.git("switch", "-q", trunk)
	d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge branch 'feature/PROJ-10-fix'", "feature/PROJ-10-fix")
	d.git("push", "-q", "origin", trunk)
	out := d.mustGraft("deploy", "test")
	if comments, _ := d.jira.snapshot(); len(comments["PROJ-10"]) != 1 {
		t.Errorf("comments = %v\n%s", comments, out)
	}
}

func TestDeployNoNewPrivsAllowsFakeSudo(t *testing.T) {
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}
	d := newDeployFixture(t, func(string, func(string) string) string {
		return `schema: 1
version: {mode: none}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    target:
      env: local
      run: [sh, deploy.sh]
      confirm: sudo
`
	})
	calls := d.fakeSudoScript(t, "exit 0")
	out, code := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "target")
	if code != 0 {
		t.Fatalf("deploy with a non-setuid sudo stand-in should run, exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(d.state, "target-run")); err != nil {
		t.Errorf("deploy did not reach the target script: %v\n%s", err, out)
	}
	if _, err := os.Stat(calls); err != nil {
		t.Errorf("sudo stand-in was not called: %v\n%s", err, out)
	}
}

func TestDeployCheckNoNewPrivsSkipsSudoSHA(t *testing.T) {
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return `schema: 1
version: {mode: none}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    target:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: ` + q("target-sha") + `, sudo: true}
`
	})
	prependSetuidSudo(t, d)
	out, code := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "check", "target")
	if code == 0 || code == 124 {
		t.Fatalf("expected no_new_privs refusal, exit %d:\n%s", code, out)
	}
	lower := strings.ToLower(out)
	if !strings.Contains(lower, "outside the sandbox") {
		t.Errorf("missing outside-the-sandbox hint:\n%s", out)
	}
	if strings.Contains(lower, "no new privileges\" flag") {
		t.Errorf("deploy check invoked sudo after refusing:\n%s", out)
	}
	if strings.Count(lower, "outside the sandbox") != 1 {
		t.Errorf("expected one outside-the-sandbox hint:\n%s", out)
	}
}

func TestDeployCheckNoNewPrivsSudo(t *testing.T) {
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}

	d := newDeployFixture(t, func(string, func(string) string) string {
		return `schema: 1
version: {mode: none}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    target:
      env: local
      run: [sh, deploy.sh]
      confirm: sudo
`
	})
	prependSetuidSudo(t, d)
	status, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), "NoNewPrivs:\t1") {
		out, code := d.graft("", "deploy", "check", "target")
		if code != 0 || !strings.Contains(out, "passes its checks now") {
			t.Fatalf("deploy check without no_new_privs should pass, exit %d:\n%s", code, out)
		}

	}

	out, code := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "check", "target")
	if code == 0 || code == 124 {
		t.Errorf("expected deploy check refusal, exit %d:\n%s", code, out)
	}
	if n := strings.Count(out, "outside the sandbox"); n != 1 {
		t.Errorf("want the hint to run outside the sandbox once, got %d:\n%s", n, out)
	}
	if strings.Contains(out, sudoNoNewPrivsMessage) {
		t.Errorf("deploy check ran sudo after refusing it:\n%s", out)
	}
}

// sudoNoNewPrivsMessage is what sudo itself prints when no_new_privs stops
// it: graft refuses before that.
const sudoNoNewPrivsMessage = `"no new privileges" flag`

// TestDeployNoNewPrivsSudo checks local confirmation before sudo and leaves
// remote deployed_sha sudo to run on the remote host.
func TestDeployNoNewPrivsSudo(t *testing.T) {
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}

	for _, tc := range []struct {
		name, env, sudoSetting string
		remote, hotfixBase     bool
	}{
		{name: "confirm", env: "local", sudoSetting: "confirm: sudo"},
		{name: "deployed_sha_local", env: "local", sudoSetting: "deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}"},
		{name: "deployed_sha_remote", env: "remote", sudoSetting: "deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}", remote: true},
		{name: "hotfix_local_base", env: "remote", sudoSetting: "deployed_sha: {path: /opt/app/TARGET_SHA}", remote: true, hotfixBase: true},
		{name: "hotfix_local_base_confirm", env: "remote", sudoSetting: "confirm: sudo\n      deployed_sha: {path: /opt/app/TARGET_SHA}", remote: true, hotfixBase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeployFixture(t, func(state string, q func(string) string) string {
				envs := "  local: {}\n"
				if tc.remote {
					envs += "  remote: {ssh: {host: example.invalid, user: deploy}}\n"
				}
				hotfix := ""
				base := ""

				if tc.hotfixBase {
					hotfix = "  hotfix: {branches: ['hotfix/*'], label: hotfix, base: base}\n"
					base = "    base:\n      env: local\n      run: [sh, deploy.sh]\n      deployed_sha: {path: /opt/app/BASE_SHA, sudo: true}\n"
				}
				return "schema: 1\nversion: {mode: file}\nenvs:\n" + envs +
					"release_notes: {jira: {project_keys: [PROJ]}}\n" + "deploy:\n  remote: origin\n" + hotfix + "  targets:\n" + base +
					"    target:\n      env: " + tc.env + "\n      run: [sh, deploy.sh]\n      " + tc.sudoSetting + "\n"
			})
			if tc.hotfixBase {
				d.git("switch", "-q", "-c", "hotfix/PROJ-123")
				d.git("push", "-q", "-u", "origin", "HEAD")
			}
			// The real setuid sudo in every case: a stand-in is never refused,
			// so a case passing with one would not show why.
			sudoDir := prependSetuidSudo(t, d)
			sshCalls := filepath.Join(d.state, "ssh-calls")
			if tc.remote {
				ssh := filepath.Join(sudoDir, "ssh")
				writeFile(t, ssh, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+yamlQuote(sshCalls)+"\nexit 0\n")
				if err := os.Chmod(ssh, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hotfixBase {
				// deploy check reads the base's record too: refused once,
				// without running sudo.
				out, _ := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "check", "target")
				if n := strings.Count(out, "outside the sandbox"); n != 1 {
					t.Errorf("deploy check: want the hint once, got %d:\n%s", n, out)
				}
				if strings.Contains(out, sudoNoNewPrivsMessage) {
					t.Errorf("deploy check ran sudo:\n%s", out)
				}
			}
			out, code := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "target")
			if strings.Contains(out, sudoNoNewPrivsMessage) {
				t.Errorf("local sudo ran under no_new_privs:\n%s", out)
			}
			if tc.remote && !tc.hotfixBase {
				if strings.Contains(out, "outside the sandbox") {
					t.Errorf("remote sudo was refused due to local no_new_privs, exit %d:\n%s", code, out)
				}
				if got := readFile(t, sshCalls); !strings.Contains(got, "sudo") {
					t.Errorf("expected a remote sudo command, got %q\n%s", got, out)
				}
				return
			}
			if code == 0 || code == 124 {
				t.Errorf("expected refusal before sudo, exit %d:\n%s", code, out)
			}
			if _, err := os.Stat(filepath.Join(d.state, "target-run")); err == nil {
				t.Errorf("deploy script ran:\n%s", out)
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if !strings.Contains(strings.ToLower(out), "outside the sandbox") {
				t.Errorf("missing outside-the-sandbox hint:\n%s", out)
			}
		})
	}
}

// TestDeployNoNewPrivsHoldWindow: a window that holds the target reads the
// holding target's record, here under a local sudo; under no_new_privs deploy
// check and deploy name the sandbox once and run no sudo, with or without
// the target's own confirm: sudo.
func TestDeployNoNewPrivsHoldWindow(t *testing.T) {
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}
	for _, tc := range []struct{ name, extra string }{
		{"plain", ""},
		{"confirm", "      confirm: sudo\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeployFixture(t, func(state string, q func(string) string) string {
				return `schema: 1
version: {mode: file, build_branches: ['hotfix/*', 'release/*']}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    test:
      env: local
      run: [sh, deploy.sh]
      version: 'echo 0.0.1'
      deployed_sha: {path: ` + q("test-sha") + `}
` + tc.extra + `    prod:
      env: local
      run: [sh, deploy.sh]
      version: 'echo 0.0.1'
      requires: test
      deployed_sha: {path: /opt/app/PROD_SHA, sudo: true}
      window: {days: [mon, thu], at: "15:00", until: "19:00", tz: Etc/GMT-3, cutoff: {days_before: 1, at: "18:00"}}
      approved_release: {statuses: [Ready for release, Done]}
release_notes:
  jira:
    project_keys: [PROJ]
`
			})
			d.at("2026-10-21 18:30")
			prependSetuidSudo(t, d)
			for _, cmd := range [][]string{{"deploy", "check", "test"}, {"deploy", "test"}} {
				out, code := d.exec(d.work, "", "timeout", append([]string{"25s", "setpriv", "--no-new-privs", graftBin}, cmd...)...)
				if n := strings.Count(out, "outside the sandbox"); n != 1 {
					t.Errorf("%v: want the hint once, got %d, exit %d:\n%s", cmd, n, code, out)
				}
				if strings.Contains(out, sudoNoNewPrivsMessage) {
					t.Errorf("%v ran sudo:\n%s", cmd, out)
				}
			}
			if _, err := os.Stat(filepath.Join(d.state, "target-run")); err == nil {
				t.Errorf("deploy script ran")
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}
