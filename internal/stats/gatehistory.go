package stats

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"
)

// LoadGateHistory loads the records needed by LightGate and SplitLightGate.
// A nested graft may change projects, so a project's records alone are not
// enough: the first pass connects runs through parent links in every project.
// The second pass decodes the project's records and those connected runs.
// Malformed records are ignored as in Load; unlike Load their number is not
// returned, since skipped records are deliberately not decoded.
func LoadGateHistory(path, project string, since time.Time) ([]Record, error) {
	return loadGateHistory(path, project, since, nil)
}

func loadGateHistory(path, project string, since time.Time, betweenPasses func()) ([]Record, error) {
	records, _, err := loadGateHistoryWithIndexStatus(path, project, since, betweenPasses)
	return records, err
}

func loadGateHistoryWithIndexStatus(path, project string, since time.Time, betweenPasses func()) ([]Record, bool, error) {
	files, err := Files(path, since)
	if err != nil {
		return nil, false, err
	}
	snapshot, err := openGateFiles(files)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		for _, f := range snapshot {
			_ = f.file.Close()
		}
	}()
	indexed, ok, indexErr := loadGateHistoryIndexed(path, snapshot, project, since, betweenPasses)
	if ok {
		return indexed, true, indexErr
	}
	if indexErr != nil {
		gateIndexFallback(indexErr)
	}
	encoded, err := json.Marshal(project)
	if err != nil {
		return nil, false, fmt.Errorf("encoding project for gate history: %w", err)
	}
	var unescaped bytes.Buffer
	enc := json.NewEncoder(&unescaped)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(project); err != nil {
		return nil, false, fmt.Errorf("encoding project for gate history: %w", err)
	}
	plain := bytes.TrimSpace(unescaped.Bytes())
	sameEncoding := bytes.Equal(plain, encoded)
	mentionsProject := func(line []byte, unusual bool) bool {
		return bytes.Contains(line, encoded) || !sameEncoding && bytes.Contains(line, plain) || unusual
	}
	roots, err := gateHistoryRoots(snapshot, project, since, mentionsProject)
	if err != nil {
		return nil, false, err
	}
	if betweenPasses != nil {
		betweenPasses()
	}

	var recs []Record
	err = scanGateFiles(snapshot, func(line []byte) {
		unusual := unusualJSON(line)
		if !mentionsProject(line, unusual) && !gateRunMatches(line, roots, unusual) {
			return
		}
		var rec Record
		if json.Unmarshal(line, &rec) == nil && validRecordKindAndTask(rec) {
			recs = append(recs, rec)
		}
	})
	return recs, false, err
}

// loadGateHistoryIndexed combines per-file derived indexes with the existing
// scanner for the current file and for files whose cache cannot be trusted.
func loadGateHistoryIndexed(path string, files []gateFile, project string, since time.Time, betweenPasses func()) ([]Record, bool, error) {
	dir, err := gateIndexDir()
	if err != nil {
		return nil, false, err
	}
	if info, statErr := os.Stat(dir); statErr == nil {
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			return nil, false, errors.New("gate index directory is unavailable or not private")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, false, fmt.Errorf("stating gate index directory: %w", statErr)
	}
	encodedProject, err := json.Marshal(project)
	if err != nil {
		return nil, true, fmt.Errorf("encoding project for indexed gate history: %w", err)
	}
	indexed, keys, indexes, links, roots, hasIndex, _, err := collectGateHistoryIndexes(files, project, since, encodedProject, plainJSON(encodedProject))
	if err != nil {
		return nil, false, err
	}
	if !hasIndex {
		return nil, false, nil
	}
	cleanGateIndexesOnce(path)
	roots = connectedGateRuns(links, roots)
	if betweenPasses != nil {
		betweenPasses()
	}
	out, err := loadGateHistoryRecords(files, project, encodedProject, plainJSON(encodedProject), indexed, keys, indexes, roots)
	if err != nil {
		return nil, false, err
	}
	if err := recheckGateHistoryFiles(files, indexed, keys); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func collectGateHistoryIndexes(files []gateFile, project string, since time.Time, encodedProject, plainProject []byte) ([]bool, []gateIndexKey, []*gateFileIndex, map[string][]string, map[string]bool, bool, bool, error) {
	indexed := make([]bool, len(files))
	keys := make([]gateIndexKey, len(files))
	indexes := make([]*gateFileIndex, len(files))
	type cachedIndex struct {
		idx *gateFileIndex
		ok  bool
	}
	cached := make([]cachedIndex, len(files))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, 2)
	for i, file := range files {
		if !rotated(file.file.Name()) {
			continue
		}
		wg.Add(1)
		go func(i int, file gateFile) {
			defer wg.Done()
			semaphore <- struct{}{}
			cached[i].idx, cached[i].ok = getGateIndex(file)
			<-semaphore
		}(i, file)
	}
	wg.Wait()
	hasIndex := false
	for _, entry := range cached {
		hasIndex = hasIndex || entry.ok
	}
	if !hasIndex {
		return indexed, keys, indexes, nil, nil, false, false, nil
	}
	links, roots := map[string][]string{}, map[string]bool{}
	for i, file := range files {
		idx, ok := cached[i].idx, cached[i].ok
		if ok {
			indexed[i], keys[i], indexes[i], hasIndex = true, idx.Key, idx, true
			addIndexedGateGraph(idx, project, since, links, roots)
			continue
		}
		if err := scanGateFiles([]gateFile{file}, func(line []byte) {
			addScannedGateGraph(line, project, since, encodedProject, plainProject, links, roots)
		}); err != nil {
			return nil, nil, nil, nil, nil, false, false, err
		}
	}
	return indexed, keys, indexes, links, roots, hasIndex, false, nil
}

func loadGateHistoryRecords(files []gateFile, project string, encodedProject, plainProject []byte, indexed []bool, keys []gateIndexKey, indexes []*gateFileIndex, roots map[string]bool) ([]Record, error) {
	var out []Record
	for i, file := range files {
		if indexed[i] {
			idx := indexes[i]
			if idx == nil {
				return nil, errGateIndexFallback
			}
			if !sameGateIndexKey(idx.Key, keys[i]) {
				return nil, errors.New("gate index changed between history passes")
			}
			lines, err := indexedGateLines(file, idx, roots, project)
			if err != nil {
				return nil, fmt.Errorf("reading indexed gate history lines: %w", err)
			}
			out, err = appendGateRecords(out, lines)
			if err != nil {
				return nil, fmt.Errorf("decoding indexed gate history lines: %w", err)
			}
			continue
		}
		if err := scanGateFiles([]gateFile{file}, func(line []byte) {
			unusual := unusualJSON(line)
			if !bytes.Contains(line, encodedProject) && !bytes.Contains(line, plainProject) && !unusual && !gateRunMatches(line, roots, unusual) {
				return
			}
			var rec Record
			if json.Unmarshal(line, &rec) == nil && validRecordKindAndTask(rec) {
				out = append(out, rec)
			}
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func recheckGateHistoryFiles(files []gateFile, indexed []bool, keys []gateIndexKey) error {
	for i, file := range files {
		if !indexed[i] {
			continue
		}
		key, err := gateIndexMetadata(file.file)
		if err != nil {
			return fmt.Errorf("rechecking journal file identity: %w", err)
		}
		if key.Ino != keys[i].Ino || key.Size != keys[i].Size || key.MtimeNS != keys[i].MtimeNS || key.Source != keys[i].Source || key.Size != file.size {
			return errors.New("journal file identity changed")
		}
	}
	return nil
}

var gateIndexCleanupBySource = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: make(map[string]struct{})}

func cleanGateIndexesOnce(path string) {
	source, err := gateIndexSource(path)
	if err != nil {
		warnGateIndexCleanup(err)
		return
	}
	gateIndexCleanupBySource.Lock()
	if _, loaded := gateIndexCleanupBySource.seen[source]; loaded {
		gateIndexCleanupBySource.Unlock()
		return
	}
	if len(gateIndexCleanupBySource.seen) >= 64 {
		clear(gateIndexCleanupBySource.seen)
	}
	gateIndexCleanupBySource.seen[source] = struct{}{}
	gateIndexCleanupBySource.Unlock()
	if err := cleanGateIndexes(path); err != nil {
		warnGateIndexCleanup(err)
	}
}

func warnGateIndexCleanup(err error) {
	if err == nil {
		return
	}
	gateIndexCleanupLogged.Do(func() { fmt.Fprintf(os.Stderr, "graft: warning: cleaning gate index: %v\n", err) })
}

func cleanGateIndexes(path string) error {
	dir, err := gateIndexDir()
	if err != nil {
		return err
	}
	if !privateGateIndexDir(dir) {
		return nil
	}
	source, err := gateIndexSource(path)
	if err != nil {
		return fmt.Errorf("identifying gate index source: %w", err)
	}
	sweepStart := time.Now()
	allFiles, err := Files(path, time.Time{})
	if err != nil {
		return fmt.Errorf("listing journal files for gate index cleanup: %w", err)
	}
	gateIndexCleanupAfterFilesForTest()
	allSnapshot, err := openGateFiles(allFiles)
	if err != nil {
		return fmt.Errorf("opening journal files for gate index cleanup: %w", err)
	}
	defer closeGateFiles(allSnapshot)
	// A rotation can move a file out from under the names returned by Files.
	// Take a second snapshot after opening the first one so moved files still
	// contribute their index under their new name.
	currentFiles, err := Files(path, time.Time{})
	if err != nil {
		return fmt.Errorf("relisting journal files for gate index cleanup: %w", err)
	}
	currentSnapshot, err := openGateFiles(currentFiles)
	if err != nil {
		return fmt.Errorf("reopening journal files for gate index cleanup: %w", err)
	}
	defer closeGateFiles(currentSnapshot)
	live := make(map[string]bool, len(allSnapshot)+len(currentSnapshot))
	for _, file := range append(allSnapshot, currentSnapshot...) {
		if !rotated(file.file.Name()) {
			continue
		}
		// The index filename contains the stable source, inode, and size key. Avoid
		// hashing file contents during cleanup on the gate's warm path.
		key, err := gateIndexMetadata(file.file)
		if err != nil {
			return fmt.Errorf("identifying journal file for gate index cleanup: %w", err)
		}
		live[gateIndexFilename(key)] = true
	}
	return sweepGateIndexesAt(dir, source, live, sweepStart)
}

var gateIndexCleanupAfterFilesForTest = func() {}

var gateIndexRecovery = struct {
	sync.Mutex
	attempted bool
}{}

// RebuildOneMissingGateIndex fills at most one missing closed-file index per
// process. Call it only after the gate decision so recovery stays off its path.
func RebuildOneMissingGateIndex(path string, since time.Time) error {
	gateIndexRecovery.Lock()
	defer gateIndexRecovery.Unlock()
	if gateIndexRecovery.attempted {
		return nil
	}
	dir, err := gateIndexDir()
	if err != nil {
		return err
	}
	files, err := Files(path, since)
	if err != nil {
		return err
	}
	snapshot, err := openGateFiles(files)
	if err != nil {
		return err
	}
	defer closeGateFiles(snapshot)
	// Files returns oldest first. Retention removes those files first, so use
	// the one most likely to remain useful: the newest rotated file.
	for i := len(snapshot) - 1; i >= 0; i-- {
		file := snapshot[i]
		if !rotated(file.file.Name()) {
			continue
		}
		key, err := gateIndexMetadata(file.file)
		if err != nil {
			return err
		}
		indexPath := gateIndexPath(dir, key)
		if _, statErr := os.Stat(indexPath); statErr == nil {
			// The decision path has already validated candidates. A corrupt current
			// version is removed there, so presence is enough here and keeps warm
			// recovery off the gate's disk-read path.
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stating gate index candidate: %w", statErr)
		}
		failed, markerErr := failedGateIndexBuild(indexPath)
		if markerErr != nil {
			return markerErr
		}
		if failed {
			continue
		}
		gateIndexRecovery.attempted = true
		var buildCause error
		fallback := func(err error) (*gateFileIndex, bool) {
			buildCause = err
			return nil, false
		}
		if _, ok := getGateIndexWithFallback(file, true, fallback); !ok {
			if buildCause == nil {
				buildCause = errors.New("index builder returned no index")
			}
			buildErr := buildCause
			if markerErr := markGateIndexBuildFailed(indexPath); markerErr != nil {
				buildErr = errors.Join(buildErr, fmt.Errorf("recording failed gate index build: %w", markerErr))
			}
			return buildErr
		}
		if err := os.Remove(gateIndexFailureMarker(indexPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing gate index failure marker: %w", err)
		}
		return cleanGateIndexes(path)
	}
	return nil
}

func gateIndexFailureMarker(indexPath string) string { return indexPath + ".failed" }

func failedGateIndexBuild(indexPath string) (bool, error) {
	marker := gateIndexFailureMarker(indexPath)
	info, err := os.Stat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking gate index failure marker: %w", err)
	}
	if time.Since(info.ModTime()) > 24*time.Hour {
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("removing expired gate index failure marker: %w", err)
		}
		return false, nil
	}
	return true, nil
}

func markGateIndexBuildFailed(indexPath string) error {
	return os.WriteFile(gateIndexFailureMarker(indexPath), nil, 0o600)
}

func closeGateFiles(files []gateFile) {
	for _, file := range files {
		if err := file.file.Close(); err != nil {
			slog.Error("closing journal snapshot", "error", err)
		}
	}
}

func plainJSON(encoded []byte) []byte {
	plain := bytes.TrimSpace(bytes.ReplaceAll(encoded, []byte(`\u003c`), []byte("<")))
	plain = bytes.TrimSpace(bytes.ReplaceAll(plain, []byte(`\u003e`), []byte(">")))
	return bytes.TrimSpace(bytes.ReplaceAll(plain, []byte(`\u0026`), []byte("&")))
}

func addIndexedGateGraph(idx *gateFileIndex, project string, since time.Time, links map[string][]string, roots map[string]bool) {
	for _, edge := range idx.Edges {
		links[edge.Run] = append(links[edge.Run], edge.Parent)
		links[edge.Parent] = append(links[edge.Parent], edge.Run)
	}
	for _, root := range idx.Roots {
		if root.Project == project && root.Time.After(since) {
			roots[root.Run] = true
		}
	}
}

func addScannedGateGraph(line []byte, project string, since time.Time, encodedProject, plainProject []byte, links map[string][]string, roots map[string]bool) {
	unusual := unusualJSON(line)
	if bytes.Contains(line, encodedProject) || bytes.Contains(line, plainProject) || unusual {
		var rec Record
		if json.Unmarshal(line, &rec) == nil && isGateHistoryRoot(rec, project, since) {
			roots[rec.Run] = true
		}
	}
	run, parent, fast := gateEdge(line, unusual)
	if !fast {
		var edge struct {
			Run    string `json:"run"`
			Parent string `json:"parent"`
		}
		if json.Unmarshal(line, &edge) == nil {
			run, parent = edge.Run, edge.Parent
		}
	}
	addGateLink(links, run, parent)
}

func addGateLink(links map[string][]string, run, parent string) {
	if run == "" || parent == "" {
		return
	}
	links[run] = append(links[run], parent)
	links[parent] = append(links[parent], run)
}

func connectedGateRuns(links map[string][]string, roots map[string]bool) map[string]bool {
	queue := make([]string, 0, len(roots))
	for id := range roots {
		queue = append(queue, id)
	}
	for i := 0; i < len(queue); i++ {
		for _, id := range links[queue[i]] {
			if !roots[id] {
				roots[id] = true
				queue = append(queue, id)
			}
		}
	}
	return roots
}

var errGateIndexFallback = errors.New("gate index read failed; use journal scan")

func appendGateRecords(out []Record, lines []indexedGateLineData) ([]Record, error) {
	for _, line := range lines {
		if !line.Decoded {
			continue
		}
		var rec Record
		if err := json.Unmarshal(line.Bytes, &rec); err != nil || !validRecordKindAndTask(rec) {
			return nil, errGateIndexFallback
		}
		out = append(out, rec)
	}
	return out, nil
}

// gateHistoryRoots includes the connected component of every relevant gate
// run. Links from malformed lines can only expand the component.
func gateHistoryRoots(files []gateFile, project string, since time.Time, mentionsProject func([]byte, bool) bool) (map[string]bool, error) {
	links := make(map[string][]string)
	roots := make(map[string]bool)
	err := scanGateFiles(files, func(line []byte) {
		unusual := unusualJSON(line)
		if mentionsProject(line, unusual) {
			var rec Record
			if json.Unmarshal(line, &rec) == nil && isGateHistoryRoot(rec, project, since) {
				roots[rec.Run] = true
			}
		}
		run, parent, fast := gateEdge(line, unusual)
		if !fast {
			var edge struct {
				Run    string `json:"run"`
				Parent string `json:"parent"`
			}
			if json.Unmarshal(line, &edge) == nil {
				run, parent = edge.Run, edge.Parent
			}
		}
		if run != "" && parent != "" {
			links[run] = append(links[run], parent)
			links[parent] = append(links[parent], run)
		}
	})
	if err != nil {
		return nil, err
	}
	queue := make([]string, 0, len(roots))
	for id := range roots {
		queue = append(queue, id)
	}
	for i := 0; i < len(queue); i++ {
		for _, id := range links[queue[i]] {
			if !roots[id] {
				roots[id] = true
				queue = append(queue, id)
			}
		}
	}
	return roots, nil
}

func isGateHistoryRoot(rec Record, project string, since time.Time) bool {
	return rec.Kind == KindTask && rec.Task == GateTask && rec.Project == project && rec.Parent == "" && rec.Steps > 0 && rec.Time.After(since) && rec.Run != ""
}

// unusualJSON says whether an escape could change a field used by the
// selection. Escapes in unrelated values such as a failure reason do not
// require decoding the entire line. An escaped key always takes the decoder.
func unusualJSON(line []byte) bool {
	if !gateHasJSONEscape(line) {
		return false
	}
	depth := 0
	for i := 0; i < len(line); {
		switch line[i] {
		case '{', '[':
			depth++
			i++
		case '}', ']':
			depth--
			i++
		case '"':
			end := gateStringEnd(line, i+1)
			if end < 0 {
				return true
			}
			if depth == 1 && gateEscapedField(line, i+1, end) {
				return true
			}
			i = end + 1
		default:
			i++
		}
	}
	return false
}

// gateEscapedField checks a top-level JSON key and its selection-relevant value.
func gateEscapedField(line []byte, start, end int) bool {
	next := gateSkipSpace(line, end+1)
	if next >= len(line) || line[next] != ':' {
		return false
	}
	key := line[start:end]
	if bytes.ContainsRune(key, '\\') {
		return true
	}
	if !bytes.EqualFold(key, []byte("project")) && !bytes.EqualFold(key, []byte("run")) && !bytes.EqualFold(key, []byte("parent")) {
		return false
	}
	next = gateSkipSpace(line, next+1)
	if next >= len(line) {
		return true
	}
	if line[next] != '"' {
		return false
	}
	valueEnd := gateStringEnd(line, next+1)
	if valueEnd < 0 {
		return true
	}
	return gateHasJSONEscape(line[next+1 : valueEnd])
}

func gateSkipSpace(line []byte, i int) int {
	for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
		i++
	}
	return i
}

// gateHasJSONEscape finds escapes that can change JSON keys or values.
func gateHasJSONEscape(line []byte) bool {
	for len(line) > 1 {
		i := bytes.IndexByte(line, '\\')
		if i < 0 || i+1 == len(line) {
			return false
		}
		if line[i+1] == 'u' || line[i+1] == '/' {
			return true
		}
		line = line[i+1:]
	}
	return false
}

// gateStringEnd finds the end of a JSON string without interpreting it.
func gateStringEnd(line []byte, start int) int {
	for start < len(line) {
		n := bytes.IndexByte(line[start:], '"')
		if n < 0 {
			return -1
		}
		end := start + n
		slashes := 0
		for j := end - 1; j >= 0 && line[j] == '\\'; j-- {
			slashes++
		}
		if slashes%2 == 0 {
			return end
		}
		start = end + 1
	}
	return -1
}

// hasFold finds a JSON key in any casing encoding/json accepts. A false
// positive inside a value is harmless: it only makes the decoder look at it.
func hasFold(line []byte, key string) bool {
	first := key[1] | 32
	chars := "rR"
	if first == 'p' {
		chars = "pP"
	}
	for len(line) >= len(key) {
		n := bytes.IndexAny(line, chars)
		if n < 0 {
			return false
		}
		if n > 0 && n-1+len(key) <= len(line) && bytes.EqualFold(line[n-1:n-1+len(key)], []byte(key)) {
			return true
		}
		line = line[n+1:]
	}
	return false
}

// gateEdge reads canonical run/parent strings without decoding unrelated
// fields. Invalid records can add links, which only admits extra records;
// the second pass still validates every record it returns.
func gateEdge(line []byte, unusual bool) (string, string, bool) {
	if unusual {
		return "", "", false
	}
	const parentKey = `"parent":"`
	const runKey = `"run":"`
	p := bytes.Index(line, []byte(parentKey))
	if p < 0 {
		return "", "", !hasFold(line, `"parent"`)
	}
	r := bytes.Index(line, []byte(runKey))
	if r < 0 {
		return "", "", false
	}
	value := func(at int, key string) (string, bool) {
		v := line[at+len(key):]
		n := bytes.IndexByte(v, '"')
		if n < 0 || bytes.ContainsRune(v[:n], '\\') || hasFold(v[n+1:], key[:len(key)-2]) {
			return "", false
		}
		return string(v[:n]), true
	}
	run, ok := value(r, runKey)
	if !ok {
		return "", "", false
	}
	parent, ok := value(p, parentKey)
	if !ok {
		return "", "", false
	}
	return run, parent, true
}

func gateRunMatches(line []byte, runs map[string]bool, unusual bool) bool {
	if len(runs) == 0 {
		return false
	}
	// The journal writer emits the run at top level in this form. For other
	// spellings, duplicate keys or escapes, let encoding/json interpret it.
	const field = `"run":"`
	_, value, ok := bytes.Cut(line, []byte(field))
	if ok && !unusual {
		end := bytes.IndexByte(value, '"')
		if end >= 0 && !bytes.ContainsRune(value[:end], '\\') && !hasFold(value[end+1:], `"run"`) {
			return runs[string(value[:end])]
		}
	}
	if !hasFold(line, `"run"`) && !unusual {
		return false
	}
	var rec struct {
		Run string `json:"run"`
	}
	return json.Unmarshal(line, &rec) == nil && runs[rec.Run]
}

type gateFile struct {
	file *os.File
	size int64
}

func openGateFiles(files []string) ([]gateFile, error) {
	var opened []gateFile
	for _, path := range files {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			for _, prev := range opened {
				_ = prev.file.Close()
			}
			return nil, fmt.Errorf("reading the stats: %w", err)
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			for _, prev := range opened {
				_ = prev.file.Close()
			}
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		opened = append(opened, gateFile{file: f, size: st.Size()})
	}
	return opened, nil
}

func scanGateFiles(files []gateFile, visit func([]byte)) error {
	for _, f := range files {
		counted := &countingReader{r: io.NewSectionReader(f.file, 0, f.size)}
		sc := bufio.NewScanner(counted)
		// No line is longer than its file, so none is too long to read.
		sc.Buffer(make([]byte, 64*1024), int(f.size)+1)
		for sc.Scan() {
			visit(sc.Bytes())
		}
		if err := sc.Err(); err != nil {
			return fmt.Errorf("reading %s: scanning stats records: %w", f.file.Name(), err)
		}
		if counted.n != f.size {
			return fmt.Errorf("reading %s: %w", f.file.Name(), io.ErrUnexpectedEOF)
		}
	}
	return nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}
