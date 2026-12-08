package deploystate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

const (
	Env     = "GRAFT_DEPLOY_ACTIVE"
	pattern = "deploy.*.reserve"
	// confirmPattern and installPattern have names of their own: an older
	// graft reads every file under pattern as a deployment and would refuse
	// one of another shape.
	confirmPattern      = "confirm.*.reserve"
	installPattern      = "install.*.reserve"
	installReadyPattern = "install-ready.*.reserve"
	registrationLock    = "registration.lock"
	directory           = "deploys"
)

type Deployment struct {
	Project string `json:"project"`
	Target  string `json:"target"`
	// Started orders deployments: an install inside one waits only for those
	// that started before it, so two deploys installing at once do not wait
	// for each other. A marker without it (an older graft's) is waited for.
	Started time.Time `json:"started"`
}

type installReady struct {
	What   string   `json:"what"`
	Bypass []string `json:"bypass"`
}

func CacheDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("getting user cache directory: %w", err)
	}
	return filepath.Join(cache, "graft", directory), nil
}

// Register records a machine-wide deployment. Reserve's OS lock drops the
// record automatically if the process exits, including a forced kill.
func Register(project, target string) (func() error, error) {
	return RegisterWaiting(context.Background(), project, target, os.Stderr)
}

// RegisterWaiting records a deployment and waits for replacement marks whose
// install has already made its decisive scan.
func RegisterWaiting(ctx context.Context, project, target string, stderr io.Writer) (func() error, error) {
	dir, err := CacheDir()
	if err != nil {
		return nil, err
	}
	guard, err := registrationGuard(ctx, dir, stderr)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(Deployment{Project: project, Target: target, Started: time.Now()})
	if err != nil {
		_ = guard.Release()
		return nil, fmt.Errorf("encoding deployment marker: %w", err)
	}
	release, err := lock.Reserve(dir, pattern, data)
	if err != nil {
		_ = guard.Release()
		return nil, fmt.Errorf("registering deployment: %w", err)
	}
	ready, err := readyInstalls(dir)
	if err != nil {
		_ = release()
		_ = guard.Release()
		return nil, err
	}
	if err := guard.Release(); err != nil {
		_ = release()
		return nil, fmt.Errorf("releasing deployment registration lock: %w", err)
	}
	identity := Identity(project, target)
	for _, row := range ready {
		if slices.Contains(row.Bypass, identity) || intersects(row.Bypass, chain()) {
			continue
		}
		if err := waitForReplacementFiles(ctx, dir, stderr, []string{row.What}, "graft: waiting for install to finish replacing", time.Minute, nil); err != nil {
			_ = release()
			return nil, err
		}
	}
	return release, nil
}

func registrationGuard(ctx context.Context, dir string, stderr io.Writer) (*lock.Lock, error) {
	return lock.Acquire(ctx, filepath.Join(dir, registrationLock), time.Minute, "deployment registration", stderr)
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func readyInstalls(dir string) ([]installReady, error) {
	files, err := lock.LiveDataRaw(dir, installReadyPattern)
	if err != nil {
		return nil, fmt.Errorf("checking installs replacing binaries: %w", err)
	}
	var rows []installReady
	for _, file := range files {
		var row installReady
		if json.Unmarshal(file.Data, &row) != nil || row.What == "" {
			row.What = file.Path
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func Active() ([]Deployment, error) {
	dir, err := CacheDir()
	if err != nil {
		return nil, err
	}
	files, err := lock.LiveData(dir, pattern)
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

func Identity(project, target string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(project + "\x00" + target))
}

func ChildIdentity(parent, project, target string) string {
	identity := Identity(project, target)
	if parent == "" {
		return identity
	}
	return parent + "," + identity
}

func OwnIdentity(identity string) bool {
	return slices.Contains(strings.Split(os.Getenv(Env), ","), identity)
}

// othersBefore are the deployments of rows an install waits for: outside a
// deploy all of them; inside one, not its own chain (named in the inherited
// environment) and only those that started before the earliest of the chain,
// so of two deploys installing at the same time the later one waits and the
// earlier one goes on.
func othersBefore(rows []Deployment) []Deployment {
	var own *Deployment
	for i := range rows {
		if OwnIdentity(Identity(rows[i].Project, rows[i].Target)) && (own == nil || earlier(rows[i], *own)) {
			own = &rows[i]
		}
	}
	var others []Deployment
	for _, row := range rows {
		// The chain's own markers start no earlier than its earliest.
		if own != nil && !earlier(row, *own) {
			continue
		}
		others = append(others, row)
	}
	return others
}

// earlier orders deployments by start, then by identity for a tie.
func earlier(a, b Deployment) bool {
	if !a.Started.Equal(b.Started) {
		return a.Started.Before(b.Started)
	}
	return Identity(a.Project, a.Target) < Identity(b.Project, b.Target)
}

// confirmation marks a top-level deployment, the one identity of Chain,
// as waiting for a person: install does not wait for it while the mark
// lives. Since bounds it to the
// deployments that started before it, so a later deployment of the same
// project and target is not taken for one.
type confirmation struct {
	Chain []string  `json:"chain"`
	Since time.Time `json:"since"`
}

// replacement is an install from its last look at the deployments until
// its last write, here and on the install hosts: a deployment confirmed
// meanwhile waits for it.
type replacement struct {
	What  string    `json:"what"`
	Since time.Time `json:"since"`
}

// afterReplacementMark runs between marking a replacement and the scan that
// decides it: a test ends a confirmation there.
var afterReplacementMark = func() {}

// chain is the identities of the deployments this process runs in.
func chain() []string {
	var ids []string
	for id := range strings.SplitSeq(os.Getenv(Env), ",") {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// Confirm runs confirm, which waits for a person (a sudo password, a
// finger on the reader). Only the confirmation of a deploy's own target in
// a top-level deploy process (deploy set, and Env names that deploy alone)
// marks its deployment as waiting for a person: install does not wait for
// it meanwhile. Such a process runs no step while it asks: its deps are
// done and its script has not started. Once confirm succeeds, the mark goes
// and Confirm waits for every install that began replacing binaries while
// it stood, so no step after the confirmation runs between an install's
// check and the end of its copies; waited gets that interval. A task's
// confirmation, or a nested deploy's, marks nothing: the parent may run
// other steps meanwhile, and install waits for the chain as for any
// running deploy.
func Confirm(ctx context.Context, stderr io.Writer, deploy bool, confirm func() error, waited func(time.Time, time.Time)) error {
	return confirmAs(ctx, chain(), deploy, stderr, confirm, waited)
}

// confirmAs is Confirm for the chain ids.
func confirmAs(ctx context.Context, ids []string, deploy bool, stderr io.Writer, confirm func() error, waited func(time.Time, time.Time)) error {
	if !deploy || len(ids) != 1 {
		return confirm()
	}
	return confirmChain(ctx, ids, stderr, confirm, waited)
}

// confirmChain runs confirm with the deployments of ids marked as waiting
// for a person.
func confirmChain(ctx context.Context, ids []string, stderr io.Writer, confirm func() error, waited func(time.Time, time.Time)) error {
	dir, err := CacheDir()
	if err != nil {
		return err
	}
	data, err := json.Marshal(confirmation{Chain: ids, Since: time.Now()})
	if err != nil {
		return fmt.Errorf("encoding confirmation marker: %w", err)
	}
	release, err := lock.Reserve(dir, confirmPattern, data)
	if err != nil {
		return fmt.Errorf("marking the deployment as waiting for confirmation: %w", err)
	}
	err = confirm()
	// A mark that stays would let an install replace binaries under the
	// steps after the confirmation: a failed release ends the run.
	if releaseErr := release(); releaseErr != nil {
		return errors.Join(err, fmt.Errorf("releasing the confirmation marker: %w", releaseErr))
	}
	if err != nil {
		return err
	}
	return waitForReplacements(ctx, dir, stderr, waited)
}

// waitForReplacements waits until no install holds a replacement mark. A
// mark it cannot read is waited for all the same.
func waitForReplacements(ctx context.Context, dir string, stderr io.Writer, waited func(time.Time, time.Time)) error {
	return waitForReplacementFiles(ctx, dir, stderr, nil, "graft: confirmed; waiting for install to finish replacing", 100*time.Millisecond, waited)
}

func waitForReplacementFiles(ctx context.Context, dir string, stderr io.Writer, names []string, prefix string, interval time.Duration, waited func(time.Time, time.Time)) error {
	var start time.Time
	var shown string
	sort.Strings(names)
	name := strings.Join(names, "; ")
	nextMessage := time.Time{}
	defer func() {
		if waited != nil && !start.IsZero() {
			waited(start, time.Now())
		}
	}()
	for {
		files, err := lock.LiveDataRaw(dir, installPattern)
		if err != nil {
			return fmt.Errorf("checking installs replacing binaries: %w", err)
		}
		if len(files) == 0 || (len(names) > 0 && !containsInstall(files, names)) {
			return nil
		}
		if len(names) == 0 {
			var whats []string
			for _, file := range files {
				var row replacement
				if json.Unmarshal(file.Data, &row) != nil || row.What == "" {
					row.What = file.Path
				}
				whats = append(whats, row.What)
			}
			sort.Strings(whats)
			name = strings.Join(whats, "; ")
		}
		if start.IsZero() {
			start = time.Now()
			nextMessage = start.Add(interval)
		}
		if name != shown {
			fmt.Fprintf(stderr, "%s %s\n", prefix, name)
			shown = name
		}
		if !time.Now().Before(nextMessage) {
			fmt.Fprintf(stderr, "graft: still waiting for install to finish replacing %s, waited %s\n", name, time.Since(start).Round(time.Millisecond))
			nextMessage = time.Now().Add(interval)
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func containsInstall(files []lock.LiveFile, whats []string) bool {
	for _, file := range files {
		var row replacement
		if json.Unmarshal(file.Data, &row) != nil || row.What == "" {
			row.What = file.Path
		}
		if slices.Contains(whats, row.What) {
			return true
		}
	}
	return false
}

// confirmations are the live confirmation marks; a mark that cannot be read
// is left out, so its deployment is waited for.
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

// awaitsPerson tells whether a confirmation mark names row and stood up
// after it started.
func awaitsPerson(row Deployment, marks []confirmation) bool {
	identity := Identity(row.Project, row.Target)
	for _, mark := range marks {
		if !row.Started.After(mark.Since) && slices.Contains(mark.Chain, identity) {
			return true
		}
	}
	return false
}

// pending splits the deployments othersBefore names into those install
// waits for and those waiting for a person.
func pending(dir string) (waiting, confirming []Deployment, err error) {
	rows, err := Active()
	if err != nil {
		return nil, nil, fmt.Errorf("checking active deployments: %w", err)
	}
	marks, err := confirmations(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range othersBefore(rows) {
		if awaitsPerson(row, marks) {
			confirming = append(confirming, row)
		} else {
			waiting = append(waiting, row)
		}
	}
	return waiting, confirming, nil
}

// describe names deployments by project and target, in order.
func describe(rows []Deployment) string {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Project != rows[j].Project {
			return rows[i].Project < rows[j].Project
		}
		return rows[i].Target < rows[j].Target
	})
	var lines []string
	for _, row := range rows {
		lines = append(lines, fmt.Sprintf("project %s target %s", row.Project, row.Target))
	}
	return strings.Join(lines, "; ")
}

// markReplacement marks an install about to replace what.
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

// WaitForOthers waits until no deployment othersBefore names is active,
// besides those waiting for a person to confirm them (one line names
// them), and reports the interval spent waiting for another deployment to
// end. It returns with what is about to be replaced marked: the caller
// writes, then calls release. The scan that lets install go is made with
// the mark standing, so a deployment confirmed after that scan finds the
// mark and starts no step until the writes end (Confirm). A deploy that
// starts after the final scan can overlap the atomic local rename: a step
// it runs between the check and the rename sees the old binary, a later
// one the new one, never a half-written file.
func WaitForOthers(ctx context.Context, timeout time.Duration, stderr io.Writer, what string, waited func(time.Time, time.Time)) (release func() error, err error) {
	dir, err := CacheDir()
	if err != nil {
		return nil, err
	}
	interval := timeout
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	var shown, skipped string
	var waitStart time.Time
	var readyRelease func() error
	var readyHandedOff bool
	nextMessage := time.Time{}
	defer func() {
		if readyRelease != nil && !readyHandedOff {
			_ = readyRelease()
		}
		if waited != nil && !waitStart.IsZero() {
			waited(waitStart, time.Now())
		}
	}()
	for {
		others, confirming, err := pending(dir)
		if err != nil {
			return nil, err
		}
		if len(others) == 0 {
			release, err := markReplacement(dir, what)
			if err != nil {
				return nil, err
			}
			afterReplacementMark()
			guard, guardErr := registrationGuard(ctx, dir, stderr)
			if guardErr != nil {
				return nil, errors.Join(guardErr, release())
			}
			if others, confirming, err = pending(dir); err != nil {
				_ = guard.Release()
				return nil, errors.Join(err, release())
			}
			if len(others) == 0 {
				bypass := make([]string, 0, len(confirming)+len(others))
				for _, row := range append(append([]Deployment(nil), confirming...), others...) {
					bypass = append(bypass, Identity(row.Project, row.Target))
				}
				readyData, marshalErr := json.Marshal(installReady{What: what, Bypass: bypass})
				if marshalErr != nil {
					_ = guard.Release()
					return nil, errors.Join(marshalErr, release())
				}
				readyRelease, err = lock.Reserve(dir, installReadyPattern, readyData)
				if err != nil {
					_ = guard.Release()
					return nil, errors.Join(fmt.Errorf("marking the install decision: %w", err), release())
				}
				if err := guard.Release(); err != nil {
					_ = readyRelease()
					readyRelease = nil
					return nil, errors.Join(err, release())
				}
				reportSkipped(stderr, confirming, &skipped)
				installRelease := release
				readyHandedOff = true
				return func() error {
					var errs []error
					if err := installRelease(); err != nil {
						errs = append(errs, err)
					}
					if readyRelease != nil {
						if err := readyRelease(); err != nil {
							errs = append(errs, err)
						}
						readyRelease = nil
					}
					return errors.Join(errs...)
				}, nil
			}
			if err := guard.Release(); err != nil {
				return nil, errors.Join(err, release())
			}
			// A confirmation ended between the scans: the deployment runs
			// its steps now, and install waits for it as for any other.
			if err := release(); err != nil {
				return nil, fmt.Errorf("releasing the install marker: %w", err)
			}
		}
		reportSkipped(stderr, confirming, &skipped)
		if waitStart.IsZero() {
			waitStart = time.Now()
			nextMessage = waitStart.Add(interval)
		}
		names := describe(others)
		if names != shown {
			fmt.Fprintf(stderr, "graft: install: waiting for deploy: %s\n", names)
			shown = names
		}
		if !time.Now().Before(nextMessage) {
			fmt.Fprintf(stderr, "graft: install: still waiting for deploy: %s, waited %s\n", names, time.Since(waitStart).Round(time.Millisecond))
			nextMessage = time.Now().Add(interval)
		}
		pause := min(time.Until(nextMessage), 100*time.Millisecond)
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// reportSkipped says once which deployments install goes past because they
// wait for a person's confirmation; shown is what it said last.
func reportSkipped(stderr io.Writer, confirming []Deployment, shown *string) {
	if len(confirming) == 0 {
		return
	}
	if names := describe(confirming); names != *shown {
		fmt.Fprintf(stderr, "graft: install: not waiting for deploy: %s: it waits for a person to confirm it\n", names)
		*shown = names
	}
}
