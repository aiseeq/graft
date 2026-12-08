// Package stats records what the processes graft runs cost: wall time, CPU
// time and peak memory of every step, one JSON line each, in a file shared
// by every graft on the machine, so that heavy tests, linters and builds can
// be found from the accumulated runs instead of by measuring them by hand.
package stats

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

// MaxSize is the size at which the file is moved to its newest old copy
// (stats.jsonl.1, the older ones moving to .2, .3…) before the next line is
// written.
const MaxSize = 20 << 20

// Retention is how long an old copy is kept after its last line: two weekly
// windows and a day, so a week compares with the week before.
const Retention = 15 * 24 * time.Hour

// MaxTestsSize is MaxSize of the tests file: a run of a large suite writes
// hundreds of kilobytes, and the flaky report needs weeks of them.
const MaxTestsSize = 64 << 20

// maxStepText is how much of a step's text a line keeps, in runes.
const maxStepText = 200

// Kinds of lines.
const (
	KindStep = "step" // one process
	KindTask = "task" // a task as a whole, everything it ran included
	// KindCacheHit is a task the cache skipped, with the costs of the run
	// whose pass it reused: what the skip saved.
	KindCacheHit  = "cache-hit"
	KindCacheMiss = "cache-miss"
)

// Record is one line of the stats file.
type Record struct {
	// Time is when the step or task finished.
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	// Project is the absolute root of the project.
	Project string `json:"project"`
	// Repo is the absolute shared Git directory, identical for every worktree.
	Repo string `json:"repo,omitempty"`
	// Here, on the line of a heavy task with a remote_heavy host that ran on
	// this machine, is why it did not go to the host; on a step line, why a
	// step stayed here, from its gate placement or its heavy task.
	Here string `json:"here,omitempty"`
	// HostWroteKey is the project/task/source key of the unfilled step that
	// used Git or wrote files on a remote host. Older records omit it and use Step.
	HostWroteKey string `json:"host_wrote_key,omitempty"`
	// HostGitRule is the rule that recognized a failed Git lookup on the host.
	HostGitRule int `json:"host_git_rule,omitempty"`
	// Mark is a short annotation shown by graft stats for this task.
	Mark string `json:"mark,omitempty"`
	// Heavy says a step runs on the same machine as its nearest heavy task.
	Heavy bool `json:"heavy,omitempty"`
	// Builtin marks a step run in graft's process. Its process cost is sampled
	// around the step rather than read from a child process exit status.
	Builtin bool `json:"builtin,omitempty"`
	// BuiltinCostKnown says the built-in step has a complete CPU sample.
	BuiltinCostKnown bool `json:"builtin_cost_known,omitempty"`
	// Profile is the kind of the run the admission of heavy tasks knows it
	// by: <repository>:<task>, the repository named by its main work tree's
	// folder for every worktree, and a graft exec <repository>:exec:<the
	// first word of its command>.
	Profile string `json:"profile,omitempty"`
	Task    string `json:"task"`
	GateKey string `json:"gate_key,omitempty"`
	// CacheChanged names the key components that differ from the last pass.
	CacheChanged []string `json:"cache_changed,omitempty"`
	// WaitedBehind names the command and task holding the queue or lock.
	WaitedBehind string `json:"waited_behind,omitempty"`
	// PastLoad records the user's explicit authorization to pass CPU load limits.
	PastLoad string `json:"past_load,omitempty"`
	// Top is what the task ran under: the graft command (commit, gate,
	// deploy, ...) or, for graft <task>, the outermost task.
	Top string `json:"top"`
	// In is, on a task line, the task or deploy it ran in, as a dep or a
	// step; absent for the outermost, and in lines written before graft
	// 2.22.
	In   string `json:"in,omitempty"`
	Step string `json:"step,omitempty"`
	// Steps is, on a task line, how many processes it ran.
	Steps int     `json:"steps,omitempty"`
	WallS float64 `json:"wall_s"`
	UserS float64 `json:"user_s"`
	SysS  float64 `json:"sys_s"`
	// MaxRSSMB is the largest peak resident memory of a single process: the
	// step's own or that of a descendant it waited for, never their sum.
	// Absent where the OS does not report it.
	MaxRSSMB *float64 `json:"max_rss_mb,omitempty"`
	// TreeMemMB is the peak of the memory the process tree held at once:
	// the step's processes and all their descendants, sampled (Watch).
	// On a task line, its largest step's. Absent where it is not read.
	TreeMemMB *float64 `json:"tree_mem_mb,omitempty"`
	// CgroupPeakMB is memory.peak of a heavy scope this graft created.
	// Absent when the scope belongs to an enclosing graft or is unavailable.
	CgroupPeakMB *float64 `json:"cgroup_peak_mb,omitempty"`
	// PIDsPeak is pids.peak of a heavy scope this graft created.
	PIDsPeak *uint64 `json:"pids_peak,omitempty"`
	// ReadMB and WriteMB are what the step and the descendants it waited for
	// read from and wrote to the storage (ru_inblock, ru_oublock), a write
	// counted when it dirties the page; on a task line, its steps' sum.
	// Absent where the OS does not report them in bytes.
	ReadMB  *float64 `json:"read_mb,omitempty"`
	WriteMB *float64 `json:"write_mb,omitempty"`
	// PeakWriteMBs is the most the process tree wrote in a second, sampled
	// (write_bytes of /proc/<pid>/io); on a task line, its largest step's.
	// Absent for a step shorter than a second and where it is not read.
	PeakWriteMBs *float64 `json:"peak_write_mbs,omitempty"`
	// LoadStart and LoadMax are the 1-minute load average when the step or
	// task started and the highest seen while it ran: a run on a loaded
	// machine is slower for that alone. A task's cover the waits before its
	// steps too (admission, lock), as its wall time does: the load it was
	// admitted at is its first step's LoadStart. Absent where it is not read.
	LoadStart *float64 `json:"load_start,omitempty"`
	LoadMax   *float64 `json:"load_max,omitempty"`
	// DBCPUS and DBMemMB are, on the line of a task with test_db, what the
	// test database's container used from the moment the database was ready
	// until the task ended: its CPU time and the most memory it held, page
	// cache and tmpfs data included. The container is shared, so a task
	// running beside it in another worktree counts too. Absent when graft
	// did not start the container or cannot see its cgroup.
	DBCPUS  *float64 `json:"db_cpu_s,omitempty"`
	DBMemMB *float64 `json:"db_mem_mb,omitempty"`
	// WaitS is, on a task line, how long the task and the tasks it ran
	// waited before their steps: in the queue of heavy tasks for the load
	// (load gate) and for their locks; on the line of a step remote_heavy's
	// host ran, and on its tasks', also the host's admission wait (WhyHost).
	// WallS includes it. Absent when nothing waited, and in lines written
	// before graft 2.21.
	WaitS float64 `json:"wait_s,omitempty"`
	// WaitWhy splits WaitS by what was waited for, in seconds: the queue of
	// heavy tasks, the tasks ready to run, the IO pressure, the swapping
	// (queue, load, io, swap; lines before graft 2.42.14 also have settle, the
	// hold after a wait, and load is the load average there), a task lock
	// (lock), a remote_heavy host's queue (host) and a deploy's sudo
	// confirmation (sudo), and preliminary machine and remote host checks
	// taking at least a second (load-check, host-check). Absent when nothing
	// waited, and in lines written before graft 2.40.
	WaitWhy map[string]float64 `json:"wait_why,omitempty"`
	// PreQueueS is, on a gate task line, time from gate start to first load
	// queue entry, minus waits in that interval already counted in WaitS
	// (including load-check and host-check). Gates without a load queue have
	// no value. It is not an admission wait.
	PreQueueS *float64 `json:"pre_queue_s,omitempty"`
	// PreQueueSkip is the short reason a gate skipped its pre-queue go fix check.
	PreQueueSkip string  `json:"pre_queue_skip,omitempty"`
	ReserveCores float64 `json:"reserve_cores,omitempty"`
	ReserveS     float64 `json:"reserve_s,omitempty"`
	ReserveEnd   string  `json:"reserve_end,omitempty"`
	// Host names the machine of remote_heavy the steps ran on; absent for
	// this one. Their CPU time and memory are of the command that sent them
	// there, not of the work.
	Host string `json:"host,omitempty"`
	// PCSteps counts steps executed on the remote PC, including split-gate
	// task records whose Host is empty.
	PCSteps int `json:"pc_steps,omitempty"`
	// Exit is the exit status; -1 when there is none (killed by a signal, or
	// a task that failed outside its processes).
	Exit int `json:"exit"`
	// Interrupted marks a task whose execution context was canceled. A failed
	// process is still a useful CPU sample; an interrupted run is not.
	Interrupted bool `json:"interrupted,omitempty"`
	// Reason is bounded output from a failed step, or its first failed step
	// on a task; empty when no output was captured or the record passed.
	Reason string `json:"reason,omitempty"`
	// Run names the graft process that wrote the line; Parent the graft
	// that started it, through a task step or a deploy script. Absent in
	// lines written before graft 2.19.
	Run    string `json:"run,omitempty"`
	Parent string `json:"parent,omitempty"`
}

// CacheMiss returns a stats line naming the key components that changed.
func CacheMiss(task string, changed []string) Record {
	return Record{Kind: KindCacheMiss, Task: task, CacheChanged: changed}
}

// EnvRun carries the run of a graft to the processes it starts: a graft
// among them records it as its parent.
const EnvRun = "GRAFT_RUN_ID"

// run and parent are this process's run and the run that started it.
var run, parent string

// StartRun names this process's run and makes it the parent of every graft
// the process starts; main calls it once, before anything is recorded.
func StartRun() error {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Errorf("naming the run: %w", err)
	}
	run, parent = hex.EncodeToString(b), os.Getenv(EnvRun)
	return os.Setenv(EnvRun, run)
}

// Nested reports that another graft started this process's run.
func Nested() bool { return parent != "" }

// Usage is what one process or a group of them cost.
type Usage struct {
	Wall, User, Sys time.Duration
	// Wait is the part of Wall a task spent waiting for the load and its
	// locks; WaitWhy splits it by what was waited for.
	Wait    time.Duration
	WaitWhy map[string]time.Duration
	// WaitSpans carries the actual intervals through nested processes.
	WaitSpans []WaitSpan
	// MaxRSS is the peak resident memory in bytes; RSSKnown is false where
	// the OS does not report it.
	MaxRSS   int64
	RSSKnown bool
	// TreeMem is the peak of the process tree's memory in bytes, known when
	// TreeKnown.
	TreeMem   int64
	TreeKnown bool
	// Read and Write are the bytes the process read and wrote, known when
	// IOKnown.
	Read, Write int64
	IOKnown     bool
	// PeakWrite is the most the process tree wrote in a second, in bytes,
	// known when PeakKnown.
	PeakWrite int64
	PeakKnown bool
	// LoadStart and LoadMax are known when LoadKnown.
	LoadStart, LoadMax float64
	LoadKnown          bool
	// DB is what the test database's container used, known when DBKnown.
	DB      DBSample
	DBKnown bool
}

// Watched adds what a Watch saw; errors other than an unsupported measure
// are returned for the caller to report.
func (s *Usage) Watched(w Sample) error {
	var errs []error
	if w.TreeErr == nil {
		s.TreeMem, s.TreeKnown = w.TreeMem, true
	} else if !Unsupported(w.TreeErr) {
		errs = append(errs, fmt.Errorf("reading the memory of the process tree: %w", w.TreeErr))
	}
	if w.PeakKnown {
		s.PeakWrite, s.PeakKnown = w.PeakWrite, true
	}
	if w.IOErr != nil && !Unsupported(w.IOErr) {
		errs = append(errs, fmt.Errorf("reading the writes of the process tree: %w", w.IOErr))
	}
	if w.LoadKnown {
		if !s.LoadKnown {
			s.LoadStart = w.LoadStart
		}
		s.LoadMax, s.LoadKnown = max(s.LoadMax, w.LoadMax), true
	} else {
		s.LoadKnown = false
	}
	if w.LoadErr != nil && !Unsupported(w.LoadErr) {
		errs = append(errs, fmt.Errorf("reading the load average: %w", w.LoadErr))
	}
	return errors.Join(errs...)
}

// FromProcess reads the usage of a finished process; wall is measured by the
// caller around the run.
func FromProcess(ps *os.ProcessState, wall time.Duration) Usage {
	rss, known := maxRSS(ps)
	read, write, ioKnown := blockIO(ps)
	return Usage{Wall: wall, User: ps.UserTime(), Sys: ps.SystemTime(), MaxRSS: rss, RSSKnown: known, Read: read, Write: write, IOKnown: ioKnown}
}

// SequentialUsage combines processes that ran one after another.
// Wall and CPU time add up; memory peaks take the largest value, known only
// when every process has a reading.
func SequentialUsage(parts []Usage) Usage {
	var use Usage
	rssKnown, treeKnown := len(parts) > 0, len(parts) > 0
	for i := range parts {
		part := &parts[i]
		use.Wall += part.Wall
		use.Add(*part)
		rssKnown = rssKnown && part.RSSKnown
		treeKnown = treeKnown && part.TreeKnown
	}
	if !rssKnown {
		use.MaxRSS, use.RSSKnown = 0, false
	}
	if !treeKnown {
		use.TreeMem, use.TreeKnown = 0, false
	}
	return use
}

// Add adds the CPU time of u and keeps the larger peak memory; wall time is
// the caller's to measure.
func (s *Usage) Add(u Usage) {
	s.User += u.User
	s.Sys += u.Sys
	s.Wait += u.Wait
	s.WaitSpans = append(s.WaitSpans, u.WaitSpans...)
	for why, d := range u.WaitWhy {
		if s.WaitWhy == nil {
			s.WaitWhy = map[string]time.Duration{}
		}
		s.WaitWhy[why] += d
	}
	if u.RSSKnown {
		s.MaxRSS = max(s.MaxRSS, u.MaxRSS)
		s.RSSKnown = true
	}
	if u.TreeKnown {
		s.TreeMem = max(s.TreeMem, u.TreeMem)
		s.TreeKnown = true
	}
	if u.IOKnown {
		s.Read += u.Read
		s.Write += u.Write
		s.IOKnown = true
	}
	if u.PeakKnown {
		s.PeakWrite = max(s.PeakWrite, u.PeakWrite)
		s.PeakKnown = true
	}
	if !u.LoadKnown {
		s.LoadKnown = false
	} else {
		s.LoadMax = max(s.LoadMax, u.LoadMax)
		if !s.LoadKnown {
			s.LoadStart = u.LoadStart
		}
		s.LoadKnown = true
	}
}

// Fill sets the usage fields of rec.
func (s Usage) Fill(rec *Record) {
	rec.WallS = seconds(s.Wall)
	rec.UserS = seconds(s.User)
	rec.SysS = seconds(s.Sys)
	rec.WaitS = seconds(s.Wait)
	rec.WaitWhy = nil
	for why, d := range s.WaitWhy {
		if rec.WaitWhy == nil {
			rec.WaitWhy = map[string]float64{}
		}
		rec.WaitWhy[why] = seconds(d)
	}
	rec.MaxRSSMB, rec.TreeMemMB = nil, nil
	if s.RSSKnown {
		rec.MaxRSSMB = megabytes(s.MaxRSS)
	}
	if s.TreeKnown {
		rec.TreeMemMB = megabytes(s.TreeMem)
	}
	rec.ReadMB, rec.WriteMB, rec.PeakWriteMBs = nil, nil, nil
	if s.IOKnown {
		rec.ReadMB, rec.WriteMB = megabytes(s.Read), megabytes(s.Write)
	}
	if s.PeakKnown {
		rec.PeakWriteMBs = megabytes(s.PeakWrite)
	}
	rec.LoadStart, rec.LoadMax = s.Loads()
	rec.DBCPUS, rec.DBMemMB = nil, nil
	if s.DBKnown {
		cpu := seconds(s.DB.CPU)
		rec.DBCPUS, rec.DBMemMB = &cpu, megabytes(s.DB.Mem)
	}
}

// Loads are LoadStart and LoadMax for a line: nil when unknown.
func (s Usage) Loads() (start, peak *float64) {
	if !s.LoadKnown {
		return nil, nil
	}
	round := func(v float64) *float64 {
		v = math.Round(v*100) / 100
		return &v
	}
	return round(s.LoadStart), round(s.LoadMax)
}

func megabytes(b int64) *float64 {
	mb := math.Round(float64(b)/(1<<20)*10) / 10
	return &mb
}

func seconds(d time.Duration) float64 { return math.Round(d.Seconds()*1000) / 1000 }

// StepText is the text of a step as a line keeps it: on one line, cut to
// maxStepText runes.
func StepText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxStepText {
		s = string(r[:maxStepText-3]) + "..."
	}
	return s
}

// Path is the stats file under the user's cache directory (XDG_CACHE_HOME
// where set).
func Path() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the cache: %w", err)
	}
	return filepath.Join(dir, "graft", "stats.jsonl"), nil
}

// TestsPath is the tests file next to the stats file at path.
func TestsPath(path string) string {
	return filepath.Join(filepath.Dir(path), "tests.jsonl")
}

// Recorder appends records to the stats file.
//
// Recording is an explicit failover: the numbers serve a later audit, so a
// write that fails is reported once per run on the warning writer and the
// task goes on, rather than failing a build over its bookkeeping.
type Recorder struct {
	warn   io.Writer
	mu     sync.Mutex
	path   string
	err    error // locating the file failed
	warned bool
}

// NewRecorder prepares a recorder of the user's stats file; warn receives
// the one warning of a failed write.
func NewRecorder(warn io.Writer) *Recorder {
	path, err := Path()
	return &Recorder{warn: warn, path: path, err: err}
}

// Write appends rec as one line. Failures are reported, not returned: see
// Recorder.
func (r *Recorder) Write(rec Record) {
	rec.Run, rec.Parent = run, parent
	if rec.Kind != KindTask || rec.Profile == "" {
		r.append(r.path, rec, MaxSize)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.err
	if err == nil {
		err = appendTaskAndHistory(r.path, rec)
	}
	r.warnLocked(err)
}

type coreHistory map[string][]float64

type CoreSample struct {
	Cores   float64 `json:"cores"`
	ActiveS float64 `json:"active_s"`
}

type classHistory struct {
	Samples []CoreSample `json:"samples"`
	P90Mode bool         `json:"p90_mode,omitempty"`
}

type classCoreHistory map[string]classHistory

func historyPath(statsPath string) string {
	return filepath.Join(filepath.Dir(statsPath), "load.cores.json")
}

func classHistoryPath(statsPath string) string {
	return filepath.Join(filepath.Dir(statsPath), "load.cores.v2.json")
}

func appendTaskAndHistory(path string, rec Record) error {
	return appendTaskAndHistoryWithLimit(path, rec, MaxSize)
}

func appendTaskAndHistoryWithLimit(path string, rec Record, maxSize int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating the stats directory %s: %w", filepath.Dir(path), err)
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("locking %s: %w", fl.Path(), err)
	}
	appendErr := appendUnderLock(path, rec, maxSize)
	if appendErr == nil {
		appendErr = appendCoreHistory(path, rec)
	}
	if appendErr == nil {
		if err := appendClassHistory(path, rec); err != nil {
			warnClassHistory(err)
		}
	}
	unlockErr := fl.Unlock()
	if unlockErr != nil {
		appendErr = errors.Join(appendErr, fmt.Errorf("unlocking %s: %w", fl.Path(), unlockErr))
	}
	if appendErr != nil {
		return appendErr
	}
	return nil
}

var classHistorySeedMu sync.Mutex
var classHistorySeeds = map[string]bool{}
var classHistoryWarning sync.Once

func warnClassHistory(err error) {
	classHistoryWarning.Do(func() { fmt.Fprintf(os.Stderr, "graft: CPU class history unavailable: %v\n", err) })
}

func startClassHistorySeed(path string) {
	if _, err := os.Stat(classHistoryPath(path)); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		warnClassHistory(err)
		return
	}
	classHistorySeedMu.Lock()
	if classHistorySeeds[path] {
		classHistorySeedMu.Unlock()
		return
	}
	classHistorySeeds[path] = true
	classHistorySeedMu.Unlock()
	go func() {
		defer func() { classHistorySeedMu.Lock(); delete(classHistorySeeds, path); classHistorySeedMu.Unlock() }()
		if _, err := seedClassHistory(path); err != nil {
			warnClassHistory(err)
		}
	}()
}

func appendCoreHistory(path string, rec Record) error {
	hp := historyPath(path)
	history := coreHistory{}
	data, err := os.ReadFile(hp)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", hp, err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &history); err != nil {
			return fmt.Errorf("decoding %s: %w", hp, err)
		}
	}
	if history == nil {
		history = coreHistory{}
	}
	activeWall := rec.WallS - rec.WaitS
	if !rec.Interrupted && activeWall >= 1 {
		history[rec.Profile] = append(history[rec.Profile], (rec.UserS+rec.SysS)/activeWall)
	}
	if len(history[rec.Profile]) > 20 {
		history[rec.Profile] = slices.Clone(history[rec.Profile][len(history[rec.Profile])-20:])
	}
	data, err = json.Marshal(history)
	if err != nil {
		return fmt.Errorf("encoding the CPU history %s: %w", hp, err)
	}
	return atomicfile.Write(hp, append(data, '\n'), 0o644)
}

func appendClassHistory(path string, rec Record) error {
	hp := classHistoryPath(path)
	history := classCoreHistory{}
	data, err := os.ReadFile(hp)
	if err == nil {
		history, err = decodeClassHistory(hp, data)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	class := rec.Profile
	if rec.PCSteps > 0 {
		class += "|split"
	}
	active := rec.WallS - rec.WaitS
	if rec.Interrupted || active < 1 || rec.Host == "pc" {
		return nil
	}
	sample := CoreSample{Cores: (rec.UserS + rec.SysS) / active, ActiveS: active}
	item := history[class]
	item.Samples = append(item.Samples, sample)
	if len(item.Samples) > 20 {
		item.Samples = slices.Clone(item.Samples[len(item.Samples)-20:])
	}
	item.P90Mode = updateP90Mode(item.Samples, item.P90Mode)
	history[class] = item
	data, err = json.Marshal(history)
	if err != nil {
		return fmt.Errorf("encoding CPU class history %s: %w", hp, err)
	}
	return atomicfile.Write(hp, append(data, '\n'), 0o644)
}

func readClassHistory(path string) (classCoreHistory, error) {
	hp := classHistoryPath(path)
	data, err := os.ReadFile(hp)
	if err == nil {
		return decodeClassHistory(hp, data)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %w", hp, err)
	}
	return classCoreHistory{}, nil
}

func decodeClassHistory(path string, data []byte) (classCoreHistory, error) {
	var history classCoreHistory
	if err := json.Unmarshal(data, &history); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	if history == nil {
		history = classCoreHistory{}
	}
	return history, nil
}

func seedClassHistory(path string) (classCoreHistory, error) {
	files, err := retainedStatsFiles(path)
	if err != nil {
		return nil, err
	}
	history := classCoreHistory{}
	pcTasks := map[string]bool{}
	// Files are visited oldest first. Step rows precede their enclosing task
	// row, so the small pending set also carries a split marker across a file
	// rotation without retaining the records themselves.
	for i := len(files) - 1; i >= 0; i-- {
		err := walkRetainedFile(path, files[i], func(rec *Record) {
			if rec.Kind == KindStep && rec.Host == "pc" {
				pcTasks[historyTaskKey(rec)] = true
				return
			}
			if rec.Kind != KindTask {
				return
			}
			key := historyTaskKey(rec)
			hasPC := rec.PCSteps > 0 || pcTasks[key]
			delete(pcTasks, key)
			if rec.Profile == "" || rec.Interrupted || rec.Host == "pc" {
				return
			}
			active := rec.WallS - rec.WaitS
			if active < 1 {
				return
			}
			class := rec.Profile
			if hasPC {
				class += "|split"
			}
			item := history[class]
			item.Samples = append(item.Samples, CoreSample{Cores: (rec.UserS + rec.SysS) / active, ActiveS: active})
			if len(item.Samples) > 20 {
				item.Samples = slices.Clone(item.Samples[len(item.Samples)-20:])
			}
			item.P90Mode = updateP90Mode(item.Samples, item.P90Mode)
			history[class] = item
		})
		if err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(history)
	if err != nil {
		return nil, fmt.Errorf("encoding seeded class CPU history: %w", err)
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return nil, err
	}
	if _, statErr := os.Stat(classHistoryPath(path)); statErr == nil {
		_ = fl.Unlock()
		return readClassHistory(path)
	}
	writeErr := atomicfile.Write(classHistoryPath(path), append(data, '\n'), 0o644)
	unlockErr := fl.Unlock()
	if err := errors.Join(writeErr, unlockErr); err != nil {
		return nil, err
	}
	return history, nil
}

func retainedStatsFiles(path string) ([]string, error) {
	// Seed a new version from retained task records so enabling it has no cold start.
	files := []string{path}
	for i := 1; ; i++ {
		old := fmt.Sprintf("%s.%d", path, i)
		if _, err := os.Stat(old); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("checking retained stats file %s: %w", old, err)
		}
		files = append(files, old)
	}
	return files, nil
}

func walkRetainedFile(statsPath, file string, visit func(*Record)) error {
	fl := flock.New(statsPath + ".lock")
	if err := fl.Lock(); err != nil {
		return err
	}
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return errors.Join(nil, fl.Unlock())
	}
	if err != nil {
		return errors.Join(fmt.Errorf("opening retained stats file %s: %w", file, err), fl.Unlock())
	}
	err = decodeRetainedRecordsEach(f, visit)
	closeErr := f.Close()
	unlockErr := fl.Unlock()
	return errors.Join(err, closeErr, unlockErr)
}

const maxRetainedRecordSize = 4 << 20

func decodeRetainedRecordsEach(r io.Reader, visit func(*Record)) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	tooLarge := false
	for {
		part, err := reader.ReadSlice('\n')
		if !tooLarge {
			if len(part) > maxRetainedRecordSize-len(line) {
				line = nil
				tooLarge = true
			} else {
				line = append(line, part...)
			}
		}
		if err == nil || errors.Is(err, io.EOF) {
			if !tooLarge && len(line) > 0 {
				var rec Record
				if json.Unmarshal(bytes.TrimSpace(line), &rec) == nil {
					visit(&rec)
				}
			}
			line = line[:0]
			tooLarge = false
			if errors.Is(err, io.EOF) {
				return nil
			}
			continue
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}

func historyTaskKey(rec *Record) string {
	task := rec.Task
	if rec.Kind == KindStep && rec.In != "" {
		task = rec.In
	}
	return rec.Run + "\x00" + task
}

func updateP90Mode(samples []CoreSample, previous bool) bool {
	if len(samples) < 20 {
		return previous
	}
	values := make([]float64, len(samples))
	mean := 0.0
	for i, s := range samples {
		values[i] = s.Cores
		mean += s.Cores
	}
	if len(values) == 0 {
		return previous
	}
	mean /= float64(len(values))
	if mean <= 0 {
		return previous
	}
	variance := 0.0
	for _, v := range values {
		variance += (v - mean) * (v - mean)
	}
	cv := math.Sqrt(variance/float64(len(values))) / mean
	if previous {
		return cv > 0.45
	}
	return cv > 0.55
}

func readClassHistoryEntry(profile string) (classHistory, bool, error) {
	path, e := Path()
	if e != nil {
		return classHistory{}, false, e
	}
	if e = os.MkdirAll(filepath.Dir(path), 0o755); e != nil {
		return classHistory{}, false, e
	}
	h, e := readClassHistory(path)
	if e != nil {
		return classHistory{}, false, e
	}
	item, ok := h[profile]
	if _, statErr := os.Stat(classHistoryPath(path)); errors.Is(statErr, os.ErrNotExist) {
		// Empty cache directories need no backfill and should not leave a
		// background reader behind after an admission falls back to legacy data.
		if _, statsErr := os.Stat(path); statsErr == nil {
			startClassHistorySeed(path)
		}
	} else if statErr != nil {
		return classHistory{}, false, statErr
	}
	return item, ok, nil
}

// ExpectedClass returns the cores and mean active duration for a task class.
// New candidate behavior is used only with at least twenty samples.
func ExpectedClass(profile string) (cores, activeS float64, ok bool, err error) {
	item, ok, err := readClassHistoryEntry(profile)
	if err != nil || !ok || len(item.Samples) == 0 {
		return 0, 0, ok, err
	}
	for _, s := range item.Samples {
		activeS += s.ActiveS
	}
	activeS /= float64(len(item.Samples))
	values := make([]float64, len(item.Samples))
	mean := 0.0
	for i, s := range item.Samples {
		values[i] = s.Cores
		mean += s.Cores
	}
	if len(values) == 0 {
		return 0, 0, false, nil
	}
	mean /= float64(len(values))
	if len(values) < 20 {
		sort.Float64s(values)
		cores = values[(9*len(values)+9)/10-1]
	} else if item.P90Mode {
		sort.Float64s(values)
		cores = values[17]
	} else {
		cores = max(mean, values[len(values)-1])
	}
	cores = math.Ceil(cores*2) / 2
	cores = min(max(cores, .5), float64(runtime.NumCPU()))
	return cores, activeS, true, nil
}

func ClassHistoryCount(profile string) (int, error) {
	item, ok, err := readClassHistoryEntry(profile)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	return len(item.Samples), nil
}

// appendUnderLock appends a stats record while the caller holds path.lock,
// which also protects the matching CPU history update.
func appendUnderLock(path string, v any, maxSize int64) error {
	line, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encoding the stats line: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating the stats directory: %w", err)
	}
	rerr := rotateUnderLock(path, maxSize)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return errors.Join(rerr, fmt.Errorf("opening %s: %w", path, err))
	}
	_, err = f.Write(append(line, '\n'))
	if err != nil {
		err = fmt.Errorf("writing %s: %w", path, err)
	}
	if cerr := f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("closing %s: %w", path, cerr))
	}
	return errors.Join(rerr, err)
}

// ExpectedCores estimates the CPU cores a profile will use from its last 20
// whole-task measurements, rounded up to half a core.
func ExpectedCores(profile string) (float64, error) {
	path, err := Path()
	if err != nil {
		return 0, err
	}
	hp := historyPath(path)
	if err := os.MkdirAll(filepath.Dir(hp), 0o755); err != nil {
		return 0, fmt.Errorf("creating the stats directory: %w", err)
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return 0, fmt.Errorf("locking %s: %w", fl.Path(), err)
	}
	defer fl.Unlock()
	data, err := os.ReadFile(hp)
	if errors.Is(err, os.ErrNotExist) {
		return min(4.0, float64(runtime.NumCPU())), nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", hp, err)
	}
	history := coreHistory{}
	if err := json.Unmarshal(data, &history); err != nil {
		return 0, fmt.Errorf("decoding %s: %w", hp, err)
	}
	values := history[profile]
	if len(values) == 0 {
		return min(4.0, float64(runtime.NumCPU())), nil
	}
	sort.Float64s(values)
	n := min(len(values), 20)
	p90 := values[(9*n+9)/10-1]
	cores := math.Ceil(p90*2) / 2
	return min(max(cores, 0.5), float64(runtime.NumCPU())), nil
}

// WriteTests appends a package run to the tests file, the same way.
func (r *Recorder) WriteTests(run PackageRun) {
	r.append(TestsPath(r.path), run, MaxTestsSize)
}

// Warn reports a problem of the records once per run, as a failed write is.
func (r *Recorder) Warn(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnLocked(err)
}

func (r *Recorder) append(path string, v any, maxSize int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.err
	if err == nil {
		err = Append(path, v, maxSize)
	}
	r.warnLocked(err)
}

func (r *Recorder) warnLocked(err error) {
	if err != nil && !r.warned {
		r.warned = true
		fmt.Fprintf(r.warn, "graft: resource stats not recorded (the task goes on): %v\n", err)
	}
}

// Append writes v to the file at path as one line, rotating the file first
// when it has reached maxSize. The line goes out in a single write to a file
// opened with O_APPEND, so lines of concurrent grafts never interleave.
func Append(path string, v any, maxSize int64) error {
	line, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encoding the stats line: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating the stats directory: %w", err)
	}
	// A rotation that failed part way (an old copy another process holds
	// open on Windows) is said, and the line still written.
	rerr := rotate(path, maxSize)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return errors.Join(rerr, fmt.Errorf("opening %s: %w", path, err))
	}
	_, err = f.Write(append(line, '\n'))
	if err != nil {
		err = fmt.Errorf("writing %s: %w", path, err)
	}
	if cerr := f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("closing %s: %w", path, cerr))
	}
	return errors.Join(rerr, err)
}

// rotate moves a full file to path.1, the old copies one number up, and
// removes the copies whose last line is older than Retention. One graft
// rotates at a time, under a lock next to the file, and checks the size
// again under it: two grafts that both saw the file full would otherwise
// rotate twice.
func rotate(path string, maxSize int64) error {
	full, err := isFull(path, maxSize)
	if err != nil || !full {
		return err
	}
	fl := flock.New(path + ".lock")
	locked, err := fl.TryLock()
	if err != nil {
		return fmt.Errorf("locking %s: %w", fl.Path(), err)
	}
	if !locked {
		return nil // another graft is rotating; append to whichever file is there
	}
	err = rotateUnderLock(path, maxSize)
	if cerr := fl.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("unlocking %s: %w", fl.Path(), cerr))
	}
	return err
}

// rotateUnderLock rechecks and shifts while the caller holds path.lock.
func rotateUnderLock(path string, maxSize int64) error {
	full, err := isFull(path, maxSize)
	if err != nil || !full {
		return err
	}
	if err := shift(path); err != nil {
		return err
	}
	return nil
}

// shift moves path to path.1 and each old copy one number up, the oldest
// first, then removes the copies past Retention.
func shift(path string) error {
	copies, err := oldCopies(path)
	if err != nil {
		return err
	}
	for i := len(copies) - 1; i >= 0; i-- {
		if err := os.Rename(copies[i].path, copyPath(path, copies[i].n+1)); err != nil {
			return fmt.Errorf("rotating %s: %w", copies[i].path, err)
		}
	}
	if err := os.Rename(path, copyPath(path, 1)); err != nil {
		return fmt.Errorf("rotating %s: %w", path, err)
	}
	if copies, err = oldCopies(path); err != nil {
		return err
	}
	var errs []error
	for _, c := range copies {
		st, err := os.Stat(c.path)
		if err != nil {
			errs = append(errs, fmt.Errorf("rotating %s: %w", path, err))
			continue
		}
		if time.Since(st.ModTime()) <= Retention {
			continue
		}
		if err := os.Remove(c.path); err != nil {
			errs = append(errs, fmt.Errorf("removing the old copy %s: %w", c.path, err))
		}
	}
	return errors.Join(errs...)
}

// oldCopy is a numbered old copy of a stats or tests file.
type oldCopy struct {
	path string
	n    int
}

func copyPath(path string, n int) string { return path + "." + strconv.Itoa(n) }

// oldCopies lists path's old copies, the newest (.1) first.
func oldCopies(path string) ([]oldCopy, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing the old copies of %s: %w", path, err)
	}
	var copies []oldCopy
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), filepath.Base(path)+".")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(suffix)
		if err != nil || n < 1 {
			continue // the lock, not a copy
		}
		copies = append(copies, oldCopy{filepath.Join(filepath.Dir(path), e.Name()), n})
	}
	slices.SortFunc(copies, func(a, b oldCopy) int { return a.n - b.n })
	return copies, nil
}

// Files lists the old copies of path and path itself, oldest first: the
// order to read them in. A copy whose last line (its modification time) is
// before since holds nothing a report from since takes, and is left out.
func Files(path string, since time.Time) ([]string, error) {
	copies, err := oldCopies(path)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(copies)+1)
	for _, c := range slices.Backward(copies) {
		st, err := os.Stat(c.path)
		if errors.Is(err, os.ErrNotExist) {
			continue // rotated away meanwhile
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", c.path, err)
		}
		if st.ModTime().Before(since) {
			continue
		}
		files = append(files, c.path)
	}
	return append(files, path), nil
}

// LogStart returns the time of the first line in the oldest copy skipped by
// Files. It reads only that line, so reports can name a log that began before
// the copies in their window without scanning the stale history.
func LogStart(path string, since time.Time) (time.Time, error) {
	if since.IsZero() {
		return time.Time{}, nil
	}
	copies, err := oldCopies(path)
	if err != nil {
		return time.Time{}, err
	}
	for i := len(copies) - 1; i >= 0; i-- {
		st, err := os.Stat(copies[i].path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("reading %s: %w", copies[i].path, err)
		}
		if !st.ModTime().Before(since) {
			return time.Time{}, nil
		}
		line, err := firstLine(copies[i].path)
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, nil
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("reading the start of %s: %w", copies[i].path, err)
		}
		var record struct {
			Time time.Time `json:"time"`
		}
		if json.Unmarshal(line, &record) != nil {
			return time.Time{}, nil
		}
		return record.Time, nil
	}
	return time.Time{}, nil
}

func firstLine(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	defer f.Close()
	var line []byte
	var chunk [256]byte
	for offset := int64(0); ; {
		n, err := f.ReadAt(chunk[:], offset)
		if n > 0 {
			if end := bytes.IndexByte(chunk[:n], '\n'); end >= 0 {
				return append(line, chunk[:end]...), nil
			}
			line = append(line, chunk[:n]...)
			offset += int64(n)
		}
		if err == io.EOF {
			return line, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the first line of %s at byte %d: %w", path, offset, err)
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
}

func isFull(path string, maxSize int64) (bool, error) {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the size of %s: %w", path, err)
	}
	return st.Size() >= maxSize, nil
}
