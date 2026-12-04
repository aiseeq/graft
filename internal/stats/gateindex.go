package stats

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const gateIndexVersion = 5
const maxGateIndexBodySize = 128 << 20
const maxGateIndexCount = 1 << 27

var gateIndexMagic = [8]byte{'G', 'R', 'A', 'F', 'T', 'G', 'I', '5'}

var gateIndexFallbackLogged sync.Once
var gateIndexCleanupLogged sync.Once
var gateIndexBuildForCache = buildGateIndex
var gateIndexRenameForCache = os.Rename
var errGateIndexOldFormat = errors.New("old or unrecognized gate index format")
var errGateIndexNewFormat = errors.New("gate index was written by a newer version")
var errGateIndexUnknownFormat = errors.New("unrecognized gate index header")

type gateIndexKey struct {
	Ino           uint64
	Size, MtimeNS int64
	Edges         string
	Source        string
}

type gateIndexRoot struct {
	Project, Run string
	Time         time.Time
	Steps        int
}

type gateIndexEdge struct {
	Run, Parent string
	Offset      int64
}

type gateIndexLine struct {
	Offset  int64
	Length  int64
	Decoded bool
}

type indexedGateLineData struct {
	Offset  int64
	Bytes   []byte
	Decoded bool
}

type gateFileIndex struct {
	Key       gateIndexKey
	Roots     []gateIndexRoot
	Edges     []gateIndexEdge
	Runs      map[string][]int64
	Projects  map[string][]int64
	Unusual   []int64
	Malformed []int64
	Lines     []gateIndexLine
}

type gateIndexEnvelope struct {
	Version  int          `json:"version"`
	Key      gateIndexKey `json:"key"`
	Checksum string       `json:"sha256"`
	Body     []byte       `json:"body"`
}

func sameGateIndexKey(a, b gateIndexKey) bool { return a == b }

func gateIndexDir() (string, error) {
	if dir := os.Getenv("GRAFT_GATE_INDEX_DIR"); dir != "" {
		return dir, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("finding user cache directory for gate index: %w", err)
	}
	return filepath.Join(cache, "graft", "gate-index"), nil
}

func gateIndexStat(f *os.File) (gateIndexKey, error) {
	key, err := gateIndexMetadata(f)
	if err != nil {
		return key, err
	}
	key.Edges, err = fileEdgeHash(f, key.Size)
	if err != nil {
		return key, err
	}
	return key, nil
}

func gateIndexMetadata(f *os.File) (gateIndexKey, error) {
	var key gateIndexKey
	info, err := f.Stat()
	if err != nil {
		return key, fmt.Errorf("stating gate history file: %w", err)
	}
	st := reflect.ValueOf(info.Sys())
	if st.Kind() == reflect.Pointer {
		st = st.Elem()
	}
	if st.Kind() != reflect.Struct {
		return key, errors.New("unsupported stat")
	}
	ino, okI := statFieldUint(st, "Ino")
	mtime, okM := statFieldNanos(st, "Mtim", "Mtimespec")
	if !okI || !okM {
		return key, errors.New("unsupported stat fields")
	}
	key.Ino, key.Size, key.MtimeNS = ino, info.Size(), mtime
	source, err := gateIndexSource(f.Name())
	if err != nil {
		return key, fmt.Errorf("resolving gate history source: %w", err)
	}
	key.Source = source
	return key, nil
}

func gateIndexPath(dir string, key gateIndexKey) string {
	return filepath.Join(dir, fmt.Sprintf("%s-%x-%x.gidx", key.Source, key.Ino, key.Size))
}

func privateGateIndexDir(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0o700
}

func loadGateIndex(path string, key gateIndexKey) (*gateFileIndex, error) {
	if !privateGateIndexDir(filepath.Dir(path)) {
		return nil, errors.New("gate index directory is unavailable or not private")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading gate index: %w", err)
	}
	version, oldJSON, err := gateIndexDataVersion(data)
	if err != nil {
		return nil, err
	}
	if version < gateIndexVersion || oldJSON {
		return nil, errGateIndexOldFormat
	}
	if version > gateIndexVersion {
		return nil, errGateIndexNewFormat
	}
	envelope, err := decodeGateIndexEnvelope(data)
	if err != nil {
		return nil, fmt.Errorf("decoding current gate index: %w", err)
	}
	if !sameGateIndexKey(envelope.Key, key) {
		return nil, errors.New("gate index key or version mismatch")
	}
	sum := sha256.Sum256(envelope.Body)
	checksum := hex.EncodeToString(sum[:])
	if checksum != envelope.Checksum {
		return nil, errors.New("gate index checksum mismatch")
	}
	zr, err := gzip.NewReader(bytes.NewReader(envelope.Body))
	if err != nil {
		return nil, fmt.Errorf("opening compressed gate index: %w", err)
	}
	defer zr.Close()
	body, err := io.ReadAll(io.LimitReader(zr, maxGateIndexBodySize+1))
	if err != nil {
		return nil, fmt.Errorf("reading gate index body: %w", err)
	}
	if len(body) > maxGateIndexBodySize {
		return nil, errors.New("gate index body exceeds size limit")
	}
	idx, err := decodeGateIndexBody(body)
	if err != nil {
		return nil, fmt.Errorf("decoding gate index: %w", err)
	}
	idx.Key = envelope.Key
	if idx.Runs == nil || idx.Projects == nil || idx.Lines == nil {
		return nil, errors.New("invalid gate index body")
	}
	return idx, nil
}

func gateIndexDataVersion(data []byte) (version int, oldJSON bool, err error) {
	if len(data) >= 12 && bytes.HasPrefix(data[:8], []byte("GRAFTGI")) {
		if data[7] < '1' || data[7] > '9' {
			return 0, false, errors.New("invalid gate index magic version")
		}
		version = int(binary.BigEndian.Uint32(data[8:12]))
		if int(data[7]-'0') != version {
			return 0, false, errors.New("gate index magic and version disagree")
		}
		return version, false, nil
	}
	var priorFormat struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(data, &priorFormat) == nil && priorFormat.Version > 0 && priorFormat.Version < gateIndexVersion {
		return priorFormat.Version, true, nil
	}
	return 0, false, errors.New("unrecognized gate index header")
}

func storeGateIndex(path string, idx *gateFileIndex) error {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	body, err := encodeGateIndexBody(idx)
	if err != nil {
		_ = zw.Close()
		return fmt.Errorf("encoding gate index body: %w", err)
	}
	if _, err := zw.Write(body); err != nil {
		_ = zw.Close()
		return fmt.Errorf("encoding gate index: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("compressing gate index: %w", err)
	}
	sum := sha256.Sum256(compressed.Bytes())
	envelope := gateIndexEnvelope{Version: gateIndexVersion, Key: idx.Key, Checksum: hex.EncodeToString(sum[:]), Body: compressed.Bytes()}
	data, err := encodeGateIndexEnvelope(envelope)
	if err != nil {
		return fmt.Errorf("encoding gate index envelope: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating gate index directory: %w", err)
	}
	if !privateGateIndexDir(filepath.Dir(path)) {
		return errors.New("gate index directory is unavailable or not private")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gate-index-"+idx.Key.Source+"-*")
	if err != nil {
		return fmt.Errorf("creating temporary gate index: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting temporary gate index permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temporary gate index: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing temporary gate index: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary gate index: %w", err)
	}
	return gateIndexRenameForCache(tmpName, path)
}

func decodeGateIndexEnvelope(data []byte) (gateIndexEnvelope, error) {
	var envelope gateIndexEnvelope
	const headerSize = 8 + 4 + 4 + sha256.Size
	if len(data) < headerSize || !bytes.HasPrefix(data[:8], []byte("GRAFTGI")) || data[7] < '1' || data[7] > '9' {
		return envelope, errors.New("invalid gate index header")
	}
	envelope.Version = int(binary.BigEndian.Uint32(data[8:12]))
	if int(data[7]-'0') != envelope.Version {
		return envelope, errors.New("gate index magic and version disagree")
	}
	keySize := int(binary.BigEndian.Uint32(data[12:16]))
	if keySize > 4096 || keySize > len(data)-headerSize {
		return envelope, errors.New("invalid gate index key length")
	}
	if err := json.Unmarshal(data[16:16+keySize], &envelope.Key); err != nil {
		return envelope, fmt.Errorf("decoding gate index key: %w", err)
	}
	checksumStart := 16 + keySize
	checksumEnd := checksumStart + sha256.Size
	envelope.Checksum = hex.EncodeToString(data[checksumStart:checksumEnd])
	envelope.Body = data[checksumEnd:]
	return envelope, nil
}

func encodeGateIndexEnvelope(envelope gateIndexEnvelope) ([]byte, error) {
	key, err := json.Marshal(envelope.Key)
	if err != nil {
		return nil, fmt.Errorf("encoding gate index key: %w", err)
	}
	if len(key) > 4096 {
		return nil, errors.New("gate index key is too large")
	}
	checksum, err := hex.DecodeString(envelope.Checksum)
	if err != nil || len(checksum) != sha256.Size {
		return nil, errors.New("invalid gate index checksum")
	}
	data := make([]byte, 16+len(key)+sha256.Size+len(envelope.Body))
	copy(data[:8], gateIndexMagic[:])
	binary.BigEndian.PutUint32(data[8:12], uint32(envelope.Version))
	binary.BigEndian.PutUint32(data[12:16], uint32(len(key)))
	copy(data[16:], key)
	copy(data[16+len(key):], checksum)
	copy(data[16+len(key)+sha256.Size:], envelope.Body)
	return data, nil
}

func encodeGateIndexBody(idx *gateFileIndex) ([]byte, error) {
	stringsByID := make(map[string]uint64)
	var stringsList []string
	addString := func(s string) {
		if _, ok := stringsByID[s]; ok {
			return
		}
		stringsByID[s] = uint64(len(stringsList))
		stringsList = append(stringsList, s)
	}
	for _, root := range idx.Roots {
		addString(root.Project)
		addString(root.Run)
	}
	for _, edge := range idx.Edges {
		addString(edge.Run)
		addString(edge.Parent)
	}
	runKeys := slices.Sorted(maps.Keys(idx.Runs))
	projectKeys := slices.Sorted(maps.Keys(idx.Projects))
	for _, key := range runKeys {
		addString(key)
	}
	for _, key := range projectKeys {
		addString(key)
	}
	var out []byte
	appendU := func(n uint64) { out = binary.AppendUvarint(out, n) }
	appendI := func(n int64) { out = binary.AppendVarint(out, n) }
	appendRef := func(s string) { appendU(stringsByID[s]) }
	appendU(uint64(len(stringsList)))
	for _, s := range stringsList {
		appendU(uint64(len(s)))
		out = append(out, s...)
	}
	appendU(uint64(len(idx.Roots)))
	for _, root := range idx.Roots {
		appendRef(root.Project)
		appendRef(root.Run)
		appendI(root.Time.Unix())
		appendU(uint64(root.Time.Nanosecond()))
		appendU(uint64(root.Steps))
	}
	appendU(uint64(len(idx.Edges)))
	for _, edge := range idx.Edges {
		appendRef(edge.Run)
		appendRef(edge.Parent)
		appendI(edge.Offset)
	}
	appendOffsetTable := func(table map[string][]int64, keys []string) {
		appendU(uint64(len(keys)))
		for _, key := range keys {
			appendRef(key)
			offsets := table[key]
			appendU(uint64(len(offsets)))
			var previous int64
			for _, offset := range offsets {
				appendU(uint64(offset - previous))
				previous = offset
			}
		}
	}
	appendOffsetTable(idx.Runs, runKeys)
	appendOffsetTable(idx.Projects, projectKeys)
	for _, offsets := range [][]int64{idx.Unusual, idx.Malformed} {
		appendU(uint64(len(offsets)))
		var previous int64
		for _, offset := range offsets {
			appendU(uint64(offset - previous))
			previous = offset
		}
	}
	appendU(uint64(len(idx.Lines)))
	var previous int64
	for _, line := range idx.Lines {
		appendU(uint64(line.Offset - previous))
		appendU(uint64(line.Length))
		if line.Decoded {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		previous = line.Offset
	}
	return out, nil
}

type gateIndexBodyReader struct {
	r       *bytes.Reader
	strings []string
}

func (r *gateIndexBodyReader) u() (uint64, error) { return binary.ReadUvarint(r.r) }
func (r *gateIndexBodyReader) i() (int64, error)  { return binary.ReadVarint(r.r) }
func (r *gateIndexBodyReader) count() (int, error) {
	n, err := r.u()
	if err != nil || n > maxGateIndexCount || n > uint64(r.r.Len()+1) {
		return 0, errors.New("invalid gate index section size")
	}
	return int(n), nil
}
func (r *gateIndexBodyReader) ref() (string, error) {
	n, err := r.u()
	if err != nil || n >= uint64(len(r.strings)) {
		return "", errors.New("invalid gate index string reference")
	}
	return r.strings[n], nil
}

func decodeGateIndexBody(data []byte) (*gateFileIndex, error) {
	r := &gateIndexBodyReader{r: bytes.NewReader(data)}
	if err := r.decodeStrings(); err != nil {
		return nil, err
	}
	idx := &gateFileIndex{Runs: map[string][]int64{}, Projects: map[string][]int64{}, Lines: []gateIndexLine{}}
	var err error
	if idx.Roots, err = r.decodeRoots(); err != nil {
		return nil, err
	}
	if idx.Edges, err = r.decodeEdges(); err != nil {
		return nil, err
	}
	if err = r.decodeOffsetTables(idx); err != nil {
		return nil, err
	}
	if idx.Unusual, err = r.decodeOffsets(); err != nil {
		return nil, err
	}
	if idx.Malformed, err = r.decodeOffsets(); err != nil {
		return nil, err
	}
	if idx.Lines, err = r.decodeLines(); err != nil {
		return nil, err
	}
	if r.r.Len() != 0 {
		return nil, errors.New("trailing gate index data")
	}
	return idx, nil
}

func (r *gateIndexBodyReader) decodeStrings() error {
	count, err := r.count()
	if err != nil {
		return err
	}
	r.strings = make([]string, count)
	for i := range r.strings {
		n, err := r.count()
		if err != nil || n > r.r.Len() {
			return errors.New("invalid gate index string size")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r.r, b); err != nil {
			return fmt.Errorf("reading gate index string: %w", err)
		}
		r.strings[i] = string(b)
	}
	return nil
}

func (r *gateIndexBodyReader) decodeRoots() ([]gateIndexRoot, error) {
	count, err := r.count()
	if err != nil {
		return nil, err
	}
	roots := make([]gateIndexRoot, count)
	for i := range roots {
		project, err := r.ref()
		if err != nil {
			return nil, err
		}
		run, err := r.ref()
		if err != nil {
			return nil, err
		}
		seconds, err := r.i()
		if err != nil {
			return nil, err
		}
		nanos, err := r.u()
		if err != nil || nanos >= 1_000_000_000 {
			return nil, errors.New("invalid gate index root time")
		}
		steps, err := r.u()
		if err != nil || steps > uint64(^uint(0)>>1) {
			return nil, errors.New("invalid gate index root")
		}
		roots[i] = gateIndexRoot{Project: project, Run: run, Time: time.Unix(seconds, int64(nanos)), Steps: int(steps)}
	}
	return roots, nil
}

func (r *gateIndexBodyReader) decodeEdges() ([]gateIndexEdge, error) {
	count, err := r.count()
	if err != nil {
		return nil, err
	}
	edges := make([]gateIndexEdge, count)
	for i := range edges {
		run, err := r.ref()
		if err != nil {
			return nil, err
		}
		parent, err := r.ref()
		if err != nil {
			return nil, err
		}
		offset, err := r.i()
		if err != nil || offset < 0 {
			return nil, errors.New("invalid gate index edge offset")
		}
		edges[i] = gateIndexEdge{Run: run, Parent: parent, Offset: offset}
	}
	return edges, nil
}

func (r *gateIndexBodyReader) decodeOffsetTables(idx *gateFileIndex) error {
	for tableIndex := range 2 {
		entries, err := r.count()
		if err != nil {
			return err
		}
		var table map[string][]int64
		if tableIndex == 0 {
			table = idx.Runs
		} else {
			table = idx.Projects
		}
		for range entries {
			key, err := r.ref()
			if err != nil {
				return err
			}
			count, err := r.count()
			if err != nil {
				return err
			}
			offsets := make([]int64, count)
			var previous int64
			for j := range offsets {
				delta, err := r.u()
				if err != nil || delta > uint64(^uint64(0)>>1)-uint64(previous) {
					return errors.New("invalid gate index offset")
				}
				previous += int64(delta)
				offsets[j] = previous
			}
			table[key] = offsets
		}
	}
	return nil
}

func (r *gateIndexBodyReader) decodeOffsets() ([]int64, error) {
	count, err := r.count()
	if err != nil {
		return nil, err
	}
	offsets := make([]int64, count)
	var previous int64
	for i := range offsets {
		delta, err := r.u()
		if err != nil || delta > uint64(^uint64(0)>>1)-uint64(previous) {
			return nil, errors.New("invalid gate index offset")
		}
		previous += int64(delta)
		offsets[i] = previous
	}
	return offsets, nil
}

func (r *gateIndexBodyReader) decodeLines() ([]gateIndexLine, error) {
	count, err := r.count()
	if err != nil {
		return nil, err
	}
	lines := make([]gateIndexLine, count)
	var previous int64
	for i := range lines {
		delta, err := r.u()
		if err != nil || delta > uint64(^uint64(0)>>1)-uint64(previous) {
			return nil, errors.New("invalid gate index line offset")
		}
		previous += int64(delta)
		length, err := r.u()
		if err != nil || length > uint64(^uint64(0)>>1) {
			return nil, errors.New("invalid gate index line length")
		}
		flag, err := r.r.ReadByte()
		if err != nil || flag > 1 {
			return nil, errors.New("invalid gate index line flag")
		}
		lines[i] = gateIndexLine{Offset: previous, Length: int64(length), Decoded: flag == 1}
	}
	return lines, nil
}

func buildGateIndex(file gateFile, key gateIndexKey) (*gateFileIndex, error) {
	idx := &gateFileIndex{Key: key, Runs: map[string][]int64{}, Projects: map[string][]int64{}, Lines: []gateIndexLine{}}
	edges := map[[2]string]int{}
	reader := bufio.NewReaderSize(io.NewSectionReader(file.file, 0, file.size), 64*1024)
	var offset int64
	for offset < file.size {
		line, newline, err := readRawGateIndexLine(reader)
		if err != nil {
			return nil, fmt.Errorf("scanning gate history for index: %w", err)
		}
		at := offset
		consumed := len(line)
		if newline {
			consumed++
		}
		offset += int64(consumed)
		idx.Lines = append(idx.Lines, gateIndexLine{Offset: at, Length: int64(len(line))})
		decoded, err := indexGateLine(idx, edges, line, at)
		if err != nil {
			return nil, err
		}
		idx.Lines[len(idx.Lines)-1].Decoded = decoded
		if !newline && offset != file.size {
			return nil, io.ErrUnexpectedEOF
		}
	}
	sort.Slice(idx.Edges, func(i, j int) bool { return idx.Edges[i].Offset < idx.Edges[j].Offset })
	return idx, nil
}

func readRawGateIndexLine(reader *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(line)+len(part) > 1<<20 {
			return nil, false, errors.New("gate history line exceeds index limit")
		}
		line = append(line, part...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		newline := len(line) > 0 && line[len(line)-1] == '\n'
		if newline {
			line = line[:len(line)-1]
		} else if len(line) >= 1<<20 {
			return nil, false, errors.New("gate history line exceeds scanner limit")
		}
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil, false, io.EOF
		}
		return line, newline, nil
	}
}

func indexGateLine(idx *gateFileIndex, edges map[[2]string]int, line []byte, at int64) (bool, error) {
	unusual := unusualJSON(line)
	if unusual {
		idx.Unusual = append(idx.Unusual, at)
	}
	rec, decoded := decodeIndexedGateRecord(line)
	if !decoded || rec.Time.IsZero() {
		idx.Malformed = append(idx.Malformed, at)
	}
	if decoded {
		indexDecodedGateRecord(idx, rec, at)
	}
	run, parent := indexedGateEdge(line, unusual)
	if run == "" && decoded {
		run = rec.Run
	}
	if run != "" {
		idx.Runs[run] = append(idx.Runs[run], at)
	}
	if run != "" && parent != "" {
		pair := [2]string{run, parent}
		if n, ok := edges[pair]; ok {
			idx.Edges[n].Offset = at
		} else {
			edges[pair] = len(idx.Edges)
			idx.Edges = append(idx.Edges, gateIndexEdge{Run: run, Parent: parent, Offset: at})
		}
	}
	return decoded, nil
}

func decodeIndexedGateRecord(line []byte) (Record, bool) {
	var rec Record
	decoded := json.Unmarshal(line, &rec) == nil && rec.Kind != "" && rec.Task != ""
	return rec, decoded
}

func indexDecodedGateRecord(idx *gateFileIndex, rec Record, at int64) {
	idx.Projects[rec.Project] = append(idx.Projects[rec.Project], at)
	if rec.Kind == KindTask && rec.Task == GateTask && rec.Project != "" && rec.Parent == "" && rec.Steps > 0 && rec.Run != "" {
		idx.Roots = append(idx.Roots, gateIndexRoot{rec.Project, rec.Run, rec.Time, rec.Steps})
	}
}

func indexedGateEdge(line []byte, unusual bool) (string, string) {
	run, parent, fast := gateEdge(line, unusual)
	if fast {
		return run, parent
	}
	var edge struct {
		Run    string `json:"run"`
		Parent string `json:"parent"`
	}
	if json.Unmarshal(line, &edge) == nil {
		return edge.Run, edge.Parent
	}
	return "", ""
}

func getGateIndex(file gateFile) (*gateFileIndex, bool) {
	return getGateIndexWithFallback(file, false, gateIndexFallback)
}

func getGateIndexWithFallback(file gateFile, build bool, fallback func(error) (*gateFileIndex, bool)) (*gateFileIndex, bool) {
	if !rotated(file.file.Name()) {
		return nil, false
	}
	dir, err := gateIndexDir()
	if err != nil {
		return fallback(err)
	}
	if err := prepareOrValidateGateIndexDir(dir, build); err != nil {
		return fallback(err)
	}
	metadata, err := gateIndexMetadata(file.file)
	if err != nil {
		return fallback(err)
	}
	if metadata.Size != file.size {
		return fallback(fmt.Errorf("gate history size mismatch: the file is %d bytes now, %d when listed", metadata.Size, file.size))
	}
	indexPath := gateIndexPath(dir, metadata)
	if !build {
		if _, err := os.Stat(indexPath); errors.Is(err, os.ErrNotExist) {
			return nil, false
		} else if err != nil {
			return fallback(fmt.Errorf("stating gate index: %w", err))
		}
	}
	return loadOrBuildGateIndexWithFallback(file, indexPath, build, fallback)
}

func prepareOrValidateGateIndexDir(dir string, build bool) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if !build {
			return err
		}
		return prepareGateIndexDir(dir)
	} else if err != nil {
		return fmt.Errorf("stating gate index directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("gate index directory is unavailable or not private")
	}
	return nil
}

func loadOrBuildGateIndexWithFallback(file gateFile, indexPath string, build bool, fallback func(error) (*gateFileIndex, bool)) (*gateFileIndex, bool) {
	before, err := gateIndexStat(file.file)
	if err != nil {
		return fallback(err)
	}
	if before.Size != file.size {
		return fallback(fmt.Errorf("gate history size mismatch: the file is %d bytes now, %d when listed", before.Size, file.size))
	}
	if idx, err := loadCachedGateIndex(before, indexPath); err == nil {
		return idx, true
	} else if !build {
		if errors.Is(err, errGateIndexOldFormat) || (!errors.Is(err, errGateIndexNewFormat) && !errors.Is(err, os.ErrNotExist)) {
			if removeErr := os.Remove(indexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return fallback(fmt.Errorf("removing invalid gate index: %w", removeErr))
			}
			if errors.Is(err, errGateIndexOldFormat) {
				return nil, false
			}
		}
		return fallback(err)
	}
	idx, err := gateIndexBuildForCache(file, before)
	if err != nil {
		return fallback(err)
	}
	after, err := gateIndexStat(file.file)
	if err != nil {
		return fallback(err)
	}
	if after.Size != file.size || !sameGateIndexKey(after, before) {
		return fallback(errors.New("gate history changed while building index"))
	}
	if err := storeGateIndex(indexPath, idx); err != nil {
		return fallback(err)
	}
	return idx, true
}

func loadCachedGateIndex(key gateIndexKey, path string) (*gateFileIndex, error) {
	return loadGateIndex(path, key)
}

func prepareGateIndexDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating gate index directory: %w", err)
	}
	if !privateGateIndexDir(dir) {
		return errors.New("gate index directory is unavailable or not private")
	}
	probe, err := os.CreateTemp(dir, ".gate-index-probe-*")
	if err != nil {
		return fmt.Errorf("checking gate index directory write access: %w", err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("closing gate index directory probe: %w", err)
	}
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("removing gate index directory probe: %w", err)
	}
	return nil
}

func gateIndexFallback(err error) (*gateFileIndex, bool) {
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errGateIndexNewFormat) {
		gateIndexFallbackLogged.Do(func() {
			fmt.Fprintf(os.Stderr, "graft: warning: gate index unavailable; scanning journal: %v\n", err)
		})
	}
	return nil, false
}

func gateIndexFallbackQuiet(error) (*gateFileIndex, bool) { return nil, false }

func indexedGateLines(file gateFile, idx *gateFileIndex, runs map[string]bool, project string) ([]indexedGateLineData, error) {
	set := map[int64]bool{}
	for _, at := range idx.Projects[project] {
		set[at] = true
	}
	for _, at := range idx.Unusual {
		set[at] = true
	}
	for run := range runs {
		for _, at := range idx.Runs[run] {
			set[at] = true
		}
	}
	offsets := slices.Sorted(maps.Keys(set))
	lines := make([]indexedGateLineData, 0, len(offsets))
	for _, at := range offsets {
		i := sort.Search(len(idx.Lines), func(i int) bool { return idx.Lines[i].Offset >= at })
		if i == len(idx.Lines) || idx.Lines[i].Offset != at || idx.Lines[i].Length > 1<<20 {
			return nil, errors.New("indexed journal line too long")
		}
		meta := idx.Lines[i]
		length := meta.Length
		if at < 0 || length < 0 || length > 1<<20 || at+length > file.size {
			return nil, errors.New("invalid indexed journal line bounds")
		}
		readLength := length
		if at+length < file.size {
			readLength++
		}
		lineBytes := make([]byte, readLength)
		if n, err := file.file.ReadAt(lineBytes, at); err != nil || int64(n) != readLength {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if readLength > length {
			if lineBytes[length] != '\n' {
				return nil, errors.New("indexed journal line is not newline terminated")
			}
			lineBytes = lineBytes[:length]
		} else if at+length != file.size {
			return nil, errors.New("unterminated indexed journal line is not final")
		}
		lines = append(lines, indexedGateLineData{Offset: at, Bytes: lineBytes, Decoded: meta.Decoded})
	}
	return lines, nil
}

func sweepGateIndexes(dir, source string, live map[string]bool) error {
	return sweepGateIndexesAt(dir, source, live, time.Now())
}

func sweepGateIndexesAt(dir, source string, live map[string]bool, sweepStart time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading gate index directory: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			if err := sweepGateIndexEntry(dir, source, live, sweepStart, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func sweepGateIndexEntry(dir, source string, live map[string]bool, sweepStart time.Time, entry os.DirEntry) error {
	name := entry.Name()
	switch {
	case strings.HasSuffix(name, ".gidx"):
		return sweepGateIndexFile(dir, source, live, sweepStart, name, entry)
	case strings.HasSuffix(name, ".gidx.failed"):
		return sweepGateFailureMarker(dir, source, live, name, entry)
	case strings.HasPrefix(name, ".gate-index-cleanup-"):
		return sweepGateCleanupTempFile(dir, name, entry)
	case isGateIndexTempName(name, source):
		return sweepGateTempFile(dir, name, entry)
	default:
		return nil
	}
}

func sweepGateIndexFile(dir, source string, live map[string]bool, sweepStart time.Time, name string, entry os.DirEntry) error {
	path := filepath.Join(dir, name)
	info, err := entry.Info()
	if err != nil {
		return fmt.Errorf("reading gate index info: %w", err)
	}
	belongs, err := orphanGateIndexBelongsTo(path, source)
	if err != nil {
		_, handleErr := handleGateIndexSweepError(path, name, source, belongs, info, err)
		return handleErr
	}
	if !belongs || live[name] {
		return nil
	}
	if !sweepStart.IsZero() && info.ModTime().After(sweepStart) {
		return nil
	}
	return removeGateIndexOrphanIfSame(path, info)
}

var gateIndexCleanupBeforeRemoveForTest = func(string) {}

// Move the checked inode out of the public name before removing it. If another
// writer replaced the name after the check, restore that replacement instead.
func removeGateIndexOrphanIfSame(path string, checked os.FileInfo) (result error) {
	gateIndexCleanupBeforeRemoveForTest(path)
	temp, err := os.CreateTemp(filepath.Dir(path), ".gate-index-cleanup-*")
	if err != nil {
		return fmt.Errorf("creating gate index cleanup temporary file: %w", err)
	}
	tempPath := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("closing gate index cleanup temporary file: %w", err)
	}
	if err := os.Remove(tempPath); err != nil {
		return fmt.Errorf("preparing gate index cleanup temporary name: %w", err)
	}
	if err := os.Rename(path, tempPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("claiming orphan gate index %q: %w", filepath.Base(path), err)
	}
	defer func() {
		if err := os.Remove(tempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("removing claimed gate index temporary file: %w", err))
		}
	}()
	moved, err := os.Stat(tempPath)
	if err != nil {
		return fmt.Errorf("stating claimed gate index %q: %w", filepath.Base(path), err)
	}
	if os.SameFile(checked, moved) {
		return removeGateIndexOrphan(tempPath)
	}
	// Link fails rather than replacing a file that appeared at path meanwhile.
	gateIndexCleanupBeforeRestoreForTest(path)
	if err := os.Link(tempPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return removeGateIndexOrphan(tempPath)
		}
		return fmt.Errorf("restoring replaced gate index %q: %w", filepath.Base(path), err)
	}
	return removeGateIndexOrphan(tempPath)
}

var gateIndexCleanupBeforeRestoreForTest = func(string) {}

func sweepGateFailureMarker(dir, source string, live map[string]bool, name string, entry os.DirEntry) error {
	indexName := strings.TrimSuffix(name, ".failed")
	if !isGateIndexFilename(indexName, source) {
		return nil
	}
	info, err := entry.Info()
	if err != nil {
		return fmt.Errorf("reading gate index failure marker info: %w", err)
	}
	if live[indexName] && time.Since(info.ModTime()) <= 24*time.Hour {
		return nil
	}
	return removeGateIndexOrphan(filepath.Join(dir, name))
}

func sweepGateTempFile(dir, name string, entry os.DirEntry) error {
	return sweepGateTempFileOlderThan(dir, name, entry, 24*time.Hour, "gate index temporary file")
}

func sweepGateCleanupTempFile(dir, name string, entry os.DirEntry) error {
	return sweepGateTempFileOlderThan(dir, name, entry, time.Hour, "gate index cleanup temporary file")
}

func sweepGateTempFileOlderThan(dir, name string, entry os.DirEntry, age time.Duration, description string) error {
	info, err := entry.Info()
	if err != nil {
		return fmt.Errorf("reading %s info: %w", description, err)
	}
	if time.Since(info.ModTime()) <= age {
		return nil
	}
	return removeGateIndexOrphan(filepath.Join(dir, name))
}

func handleGateIndexSweepError(path, name, source string, belongs bool, info os.FileInfo, err error) (bool, error) {
	if errors.Is(err, errGateIndexNewFormat) {
		return false, nil
	}
	if !errors.Is(err, errGateIndexOldFormat) {
		warnGateIndexCleanup(err)
		return false, nil
	}
	removed, removeErr := removeRecognizedOldGateIndex(path, name, source, belongs, info)
	if removeErr != nil {
		return false, removeErr
	}
	if !removed {
		warnGateIndexCleanup(err)
	}
	return removed, nil
}

func removeRecognizedOldGateIndex(path, name, source string, belongs bool, info os.FileInfo) (bool, error) {
	if !belongs && !isGateIndexFilename(name, source) {
		return false, nil
	}
	gateIndexCleanupBeforeOldFormatRemoveForTest(path)
	if err := removeGateIndexOrphanIfSame(path, info); err != nil {
		return true, err
	}
	return true, nil
}

var gateIndexCleanupBeforeOldFormatRemoveForTest = func(string) {}

func orphanGateIndexBelongsTo(path, source string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stating orphan gate index: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxGateIndexBodySize+(2<<20) {
		return false, nil
	}
	version, oldJSON, key, err := readGateIndexHeader(path)
	if errors.Is(err, errGateIndexUnknownFormat) {
		if isGateIndexFilename(filepath.Base(path), source) {
			return true, errGateIndexOldFormat
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading gate index header %q: %w", filepath.Base(path), err)
	}
	if version < gateIndexVersion || oldJSON {
		return true, errGateIndexOldFormat
	}
	if version > gateIndexVersion {
		return false, errGateIndexNewFormat
	}
	return key.Source == source, nil
}

func readGateIndexHeader(path string) (int, bool, gateIndexKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, gateIndexKey{}, fmt.Errorf("opening gate index header: %w", err)
	}
	defer f.Close()
	var header [16]byte
	if _, err := io.ReadFull(f, header[:]); err == nil && bytes.HasPrefix(header[:8], []byte("GRAFTGI")) {
		return readBinaryGateIndexHeader(f, header)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, false, gateIndexKey{}, fmt.Errorf("seeking gate index header: %w", err)
	}
	return readPriorFormatHeader(f)
}

func readBinaryGateIndexHeader(f io.Reader, header [16]byte) (int, bool, gateIndexKey, error) {
	var key gateIndexKey
	version := int(binary.BigEndian.Uint32(header[8:12]))
	if header[7] < '1' || header[7] > '9' || int(header[7]-'0') != version {
		return 0, false, key, errors.New("invalid gate index version header")
	}
	keyLen := int(binary.BigEndian.Uint32(header[12:16]))
	if keyLen > 4096 {
		return 0, false, key, errors.New("invalid gate index key length")
	}
	data := make([]byte, keyLen)
	if _, err := io.ReadFull(f, data); err != nil {
		return 0, false, key, fmt.Errorf("reading gate index key: %w", err)
	}
	if err := json.Unmarshal(data, &key); err != nil {
		return version, false, key, fmt.Errorf("decoding gate index key: %w", err)
	}
	return version, false, key, nil
}

func readPriorFormatHeader(f io.Reader) (int, bool, gateIndexKey, error) {
	decoder := json.NewDecoder(f)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return 0, false, gateIndexKey{}, errGateIndexUnknownFormat
	}
	version, err := scanPriorFormatVersion(decoder)
	if err == nil && version > 0 && version < gateIndexVersion {
		return version, true, gateIndexKey{}, nil
	}
	return 0, false, gateIndexKey{}, errGateIndexUnknownFormat
}

func scanPriorFormatVersion(decoder *json.Decoder) (int, error) {
	for decoder.More() {
		field, err := decoder.Token()
		if err != nil {
			return 0, fmt.Errorf("reading prior gate index field: %w", err)
		}
		name, ok := field.(string)
		if !ok {
			return 0, errors.New("invalid legacy gate index field")
		}
		if name == "version" {
			var version int
			err := decoder.Decode(&version)
			if err != nil {
				return 0, fmt.Errorf("reading prior gate index version: %w", err)
			}
			return version, nil
		}
		var discard json.RawMessage
		if err := decoder.Decode(&discard); err != nil {
			return 0, fmt.Errorf("reading prior gate index field value: %w", err)
		}
	}
	return 0, errors.New("legacy gate index version is missing")
}

func isGateIndexFilename(name, source string) bool {
	prefix := source + "-"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".gidx") {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".gidx"), "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, part := range parts {
		if _, err := strconv.ParseUint(part, 16, 64); err != nil {
			return false
		}
	}
	return true
}

func isGateIndexTempName(name, source string) bool {
	prefix := ".gate-index-" + source + "-"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, prefix)
	if len(suffix) < 1 || len(suffix) > 10 {
		return false
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func removeGateIndexOrphan(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing orphan gate index %q: %w", filepath.Base(path), err)
	}
	return nil
}

func gateIndexFilename(key gateIndexKey) string { return filepath.Base(gateIndexPath("", key)) }

func gateIndexSource(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving gate index source path: %w", err)
	}
	absolute = filepath.Clean(absolute)
	base := filepath.Base(absolute)
	dot := strings.LastIndexByte(base, '.')
	if dot > 0 {
		if n, parseErr := strconv.Atoi(base[dot+1:]); parseErr == nil && n > 0 {
			absolute = filepath.Join(filepath.Dir(absolute), base[:dot])
		}
	}
	sum := sha256.Sum256([]byte(absolute))
	return hex.EncodeToString(sum[:]), nil
}

func gateIndexMalformedInRange(idx *gateFileIndex, start, end int64) int {
	first := sort.Search(len(idx.Malformed), func(i int) bool { return idx.Malformed[i] >= start })
	last := sort.Search(len(idx.Malformed), func(i int) bool { return idx.Malformed[i] >= end })
	return last - first
}
