package deploystate

// The marks of the graft before gate.lock and the slots, read for one
// release: a deploy or an install of that graft may still run when this one
// is installed. Remove this file a release later.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

const (
	// Env names the deployments a process runs in, for an older graft run
	// inside a deploy of this one.
	Env = "GRAFT_DEPLOY_ACTIVE"
	// oldDeployPattern is an older deploy's mark; confirmPattern its mark
	// while it asks a person; installPattern an older install's mark while
	// it writes, which an older deploy waits for once confirmed. This graft
	// holds one too while it writes: an older deploy confirmed meanwhile
	// waits for it, and a deploy of this graft names what it waits for.
	oldDeployPattern = "deploy.*.reserve"
	confirmPattern   = "confirm.*.reserve"
	installPattern   = "install.*.reserve"
)

// Deployment is an older deploy's mark.
type Deployment struct {
	Project string    `json:"project"`
	Target  string    `json:"target"`
	Started time.Time `json:"started"`
}

// Identity names a deployment in Env.
func Identity(project, target string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(project + "\x00" + target))
}

// ChildIdentity is Env inside a deploy of project and target run in parent.
func ChildIdentity(parent, project, target string) string {
	identity := Identity(project, target)
	if parent == "" {
		return identity
	}
	return parent + "," + identity
}

// inChain tells whether env, an Env value, names the deployment.
func inChain(env, identity string) bool {
	return slices.Contains(strings.Split(env, ","), identity)
}

// oldNode names an older deploy in the waits of the install wait notes, by
// its identity.
func oldNode(identity string) string { return "old:" + identity }

// oldDeploys reads the older deploys' marks.
func oldDeploys(dir string) ([]Deployment, error) {
	files, err := lock.LiveData(dir, oldDeployPattern)
	if err != nil {
		return nil, err
	}
	rows := make([]Deployment, 0, len(files))
	for _, file := range files {
		var row Deployment
		if err := json.Unmarshal(file.Data, &row); err != nil {
			return nil, fmt.Errorf("decoding deployment %s: %w", file.Path, err)
		}
		if row.Project == "" || row.Target == "" {
			return nil, fmt.Errorf("decoding deployment %s: project and target are required", file.Path)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// othersBefore is the older graft's choice of the deployments an install
// waits for: outside a deploy all of them; inside one, not its own chain
// (env, the install's Env) and only those that started before the earliest
// of the chain.
func othersBefore(rows []Deployment, env string) []Deployment {
	var own *Deployment
	for i := range rows {
		if inChain(env, Identity(rows[i].Project, rows[i].Target)) && (own == nil || earlier(rows[i], *own)) {
			own = &rows[i]
		}
	}
	var others []Deployment
	for _, row := range rows {
		if own != nil && !earlier(row, *own) {
			continue
		}
		others = append(others, row)
	}
	return others
}

func earlier(a, b Deployment) bool {
	if !a.Started.Equal(b.Started) {
		return a.Started.Before(b.Started)
	}
	return Identity(a.Project, a.Target) < Identity(b.Project, b.Target)
}

// confirmation is an older top-level deploy asking a person.
type confirmation struct {
	Chain []string  `json:"chain"`
	Since time.Time `json:"since"`
}

// replacement is an install writing: what it replaces.
type replacement struct {
	What  string    `json:"what"`
	Since time.Time `json:"since"`
}

func confirmations(dir string) ([]confirmation, error) {
	files, err := lock.LiveDataRaw(dir, confirmPattern)
	if err != nil {
		return nil, fmt.Errorf("checking deployments waiting for confirmation: %w", err)
	}
	var marks []confirmation
	for _, file := range files {
		var mark confirmation
		if json.Unmarshal(file.Data, &mark) == nil {
			marks = append(marks, mark)
		}
	}
	return marks, nil
}

func awaitsPerson(row Deployment, marks []confirmation) bool {
	identity := Identity(row.Project, row.Target)
	for _, mark := range marks {
		if !row.Started.After(mark.Since) && slices.Contains(mark.Chain, identity) {
			return true
		}
	}
	return false
}

// oldPending reads the older deploys for an install whose Env is env: own
// are the identities of those it runs in; the others the older graft's
// rules make it wait for are split into pending and those asking a person.
func oldPending(dir, env string) (own []string, pending, confirming []Deployment, err error) {
	rows, err := oldDeploys(dir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("checking active deployments: %w", err)
	}
	marks, err := confirmations(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, row := range rows {
		if identity := Identity(row.Project, row.Target); inChain(env, identity) {
			own = append(own, identity)
		}
	}
	for _, row := range othersBefore(rows, env) {
		if awaitsPerson(row, marks) {
			confirming = append(confirming, row)
		} else {
			pending = append(pending, row)
		}
	}
	return own, pending, confirming, nil
}

// markReplacement marks an install about to write what.
func markReplacement(dir, what string) (func() error, error) {
	data, err := json.Marshal(replacement{What: what, Since: time.Now()})
	if err != nil {
		return nil, fmt.Errorf("encoding install marker: %w", err)
	}
	release, err := lock.Reserve(dir, installPattern, data)
	if err != nil {
		return nil, fmt.Errorf("marking the install: %w", err)
	}
	return release, nil
}

// replacing names what the installs writing now replace, from their marks.
func replacing(dir string) ([]string, error) {
	files, err := lock.LiveDataRaw(dir, installPattern)
	if err != nil {
		return nil, fmt.Errorf("checking installs replacing binaries: %w", err)
	}
	var whats []string
	for _, file := range files {
		var row replacement
		if json.Unmarshal(file.Data, &row) != nil || row.What == "" {
			row.What = file.Path
		}
		whats = append(whats, row.What)
	}
	slices.Sort(whats)
	return whats, nil
}
