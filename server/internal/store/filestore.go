package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

const (
	flushInterval = 200 * time.Millisecond
	fileMode      = 0o600
	dirMode       = 0o700
)

// FileConfig configures the default file-backed store.
type FileConfig struct {
	SnapshotPath string
	HistoryDir   string
	MaxBytes     int64
	Keep         int
	Logger       *slog.Logger
}

type envelope struct {
	Seq  uint64          `json:"seq"`
	TS   time.Time       `json:"ts"`
	Data json.RawMessage `json:"data"`
}

type segment struct {
	num  int
	path string
}

type journal struct {
	mu       sync.Mutex
	dir      string
	prefix   string
	audit    bool
	log      *slog.Logger
	maxBytes int64
	keep     int

	seq   uint64
	last  string // audit hash chain head
	seg   int
	f     *os.File
	w     *bufio.Writer
	size  int64
	dirty bool
}

// FileStore persists a hot snapshot plus segmented JSONL task/audit journals.
type FileStore struct {
	cfg   FileConfig
	log   *slog.Logger
	tasks *journal
	audit *journal
	snap  sync.Mutex
	done  chan struct{}
	wg    sync.WaitGroup
}

// Open initializes the file store, recovering journals and tolerating a
// truncated or corrupt tail.
func Open(cfg FileConfig) (*FileStore, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HistoryDir == "" && cfg.SnapshotPath != "" {
		cfg.HistoryDir = filepath.Dir(cfg.SnapshotPath)
	}
	if cfg.HistoryDir == "" {
		return nil, errors.New("store: HistoryDir required")
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.Keep <= 0 {
		cfg.Keep = DefaultKeep
	}
	if err := os.MkdirAll(cfg.HistoryDir, dirMode); err != nil {
		return nil, err
	}
	tasks, err := openJournal(cfg.HistoryDir, "tasks", cfg.MaxBytes, cfg.Keep, false, cfg.Logger)
	if err != nil {
		return nil, err
	}
	audit, err := openJournal(cfg.HistoryDir, "audit", cfg.MaxBytes, cfg.Keep, true, cfg.Logger)
	if err != nil {
		_ = tasks.close()
		return nil, err
	}
	fs := &FileStore{
		cfg: cfg, log: cfg.Logger, tasks: tasks, audit: audit, done: make(chan struct{}),
	}
	fs.wg.Add(1)
	go fs.flushLoop()
	return fs, nil
}

func (fs *FileStore) flushLoop() {
	defer fs.wg.Done()
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-fs.done:
			return
		case <-ticker.C:
			fs.tasks.flush(false)
		}
	}
}

// Close flushes and fsyncs both journals.
func (fs *FileStore) Close() error {
	close(fs.done)
	fs.wg.Wait()
	err1 := fs.tasks.close()
	err2 := fs.audit.close()
	if err1 != nil {
		return err1
	}
	return err2
}

func openJournal(dir, prefix string, maxBytes int64, keep int, audit bool, log *slog.Logger) (*journal, error) {
	j := &journal{
		dir: dir, prefix: prefix, audit: audit, log: log,
		maxBytes: maxBytes, keep: keep,
	}
	segs := listSegments(dir, prefix)
	if len(segs) > 0 {
		last := segs[len(segs)-1]
		if err := trimPartial(last.path); err != nil {
			return nil, err
		}
	}
	for _, seg := range segs {
		if err := j.scan(seg.path); err != nil {
			return nil, err
		}
	}
	if len(segs) > 0 {
		j.seg = segs[len(segs)-1].num
		if err := j.openSegment(j.seg, false); err != nil {
			return nil, err
		}
	} else {
		j.seg = 1
		if err := j.openSegment(j.seg, true); err != nil {
			return nil, err
		}
	}
	return j, nil
}

func (j *journal) scan(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var env envelope
		if err := json.Unmarshal(line, &env); err != nil {
			j.log.Warn("ignoring corrupt journal line", "file", filepath.Base(path), "err", err)
			continue
		}
		if env.Seq > j.seq {
			j.seq = env.Seq
		}
		if j.audit {
			var rec AuditRecord
			if err := json.Unmarshal(env.Data, &rec); err != nil {
				continue
			}
			expected := auditHash(j.last, rec)
			if rec.Hash != expected {
				j.log.Warn("audit hash chain mismatch", "file", filepath.Base(path), "seq", env.Seq)
			}
			j.last = rec.Hash
		}
	}
	return nil
}

// trimPartial drops a trailing partial line left by a crash.
func trimPartial(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, fileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	if _, err := f.Seek(-1, io.SeekEnd); err != nil {
		return err
	}
	var last [1]byte
	if _, err := f.Read(last[:]); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	idx := bytes.LastIndexByte(data, '\n')
	newSize := int64(idx + 1)
	if idx < 0 {
		newSize = 0
	}
	return f.Truncate(newSize)
}

func listSegments(dir, prefix string) []segment {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var segs []segment
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix+"-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, prefix+"-"), ".jsonl")
		n, err := strconv.Atoi(mid)
		if err != nil {
			continue
		}
		segs = append(segs, segment{num: n, path: filepath.Join(dir, name)})
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].num < segs[j].num })
	return segs
}

func (j *journal) segmentPath(num int) string {
	return filepath.Join(j.dir, j.prefix+"-"+pad6(num)+".jsonl")
}

func pad6(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}

func (j *journal) openSegment(num int, create bool) error {
	path := j.segmentPath(num)
	flags := os.O_WRONLY | os.O_APPEND
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, fileMode)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	j.f = f
	j.w = bufio.NewWriter(f)
	j.size = info.Size()
	j.seg = num
	return nil
}

func (j *journal) rotateLocked() error {
	if err := j.flushLocked(true); err != nil {
		return err
	}
	if err := j.f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(j.segmentPath(j.seg), fileMode); err != nil {
		return err
	}
	if err := j.openSegment(j.seg+1, true); err != nil {
		return err
	}
	segs := listSegments(j.dir, j.prefix)
	for len(segs) > j.keep {
		if err := os.Remove(segs[0].path); err != nil {
			return err
		}
		segs = segs[1:]
	}
	return nil
}

func (j *journal) flush(force bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.flushLocked(force)
}

func (j *journal) flushLocked(force bool) error {
	if j.w == nil {
		return nil
	}
	if err := j.w.Flush(); err != nil {
		return err
	}
	if (force || j.dirty) && j.f != nil {
		if err := j.f.Sync(); err != nil {
			return err
		}
		j.dirty = false
	}
	return nil
}

// writeLocked appends one journal line with the caller-computed sequence.
func (j *journal) writeLocked(seq uint64, data []byte, syncNow bool) error {
	line, err := json.Marshal(envelope{Seq: seq, TS: time.Now().UTC(), Data: data})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if j.size > 0 && j.size+int64(len(line)) > j.maxBytes {
		if err := j.rotateLocked(); err != nil {
			return err
		}
	}
	if _, err := j.w.Write(line); err != nil {
		return err
	}
	j.size += int64(len(line))
	j.seq = seq
	j.dirty = true
	if syncNow {
		return j.flushLocked(true)
	}
	return nil
}

func (j *journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.flushLocked(true); err != nil {
		return err
	}
	if j.f != nil {
		return j.f.Close()
	}
	return nil
}

func auditHash(prev string, rec AuditRecord) string {
	rec.Hash = ""
	b, _ := json.Marshal(rec)
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte{'\n'})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// AppendTask appends a finalized task record; fsync is batched.
func (fs *FileStore) AppendTask(t taskqueue.Task) error {
	t.Seq = 0
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	j := fs.tasks
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.writeLocked(j.seq+1, data, false)
}

// AppendAudit appends an audit record with a hash chain and fsyncs it.
func (fs *FileStore) AppendAudit(rec AuditRecord) error {
	j := fs.audit
	j.mu.Lock()
	defer j.mu.Unlock()
	seq := j.seq + 1
	rec.Seq = seq
	rec.PrevHash = j.last
	rec.Hash = auditHash(j.last, rec)
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := j.writeLocked(seq, data, true); err != nil {
		return err
	}
	j.last = rec.Hash
	return nil
}

// query scans journal segments newest-first, invoking visit until it returns false.
func (j *journal) query(visit func(seq uint64, data json.RawMessage) bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.w != nil {
		if err := j.w.Flush(); err != nil {
			return err
		}
	}
	segs := listSegments(j.dir, j.prefix)
	for i := len(segs) - 1; i >= 0; i-- {
		data, err := os.ReadFile(segs[i].path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		lines := bytes.Split(data, []byte{'\n'})
		for k := len(lines) - 1; k >= 0; k-- {
			line := bytes.TrimSpace(lines[k])
			if len(line) == 0 {
				continue
			}
			var env envelope
			if err := json.Unmarshal(line, &env); err != nil {
				continue
			}
			if !visit(env.Seq, env.Data) {
				return nil
			}
		}
	}
	return nil
}

func (fs *FileStore) QueryTasks(q TaskQuery) (TaskPage, error) {
	limit := clampLimit(q.Limit, DefaultTaskLimit, MaxTaskLimit)
	cursor, err := DecodeCursor(q.Cursor)
	if err != nil {
		return TaskPage{}, err
	}
	hasCursor := q.Cursor != ""
	var out []taskqueue.Task
	err = fs.tasks.query(func(seq uint64, data json.RawMessage) bool {
		if hasCursor && seq >= cursor {
			return true
		}
		var t taskqueue.Task
		if err := json.Unmarshal(data, &t); err != nil {
			return true
		}
		if !MatchTask(t, q) {
			return true
		}
		t.Seq = seq
		out = append(out, t)
		return len(out) < limit+1
	})
	if err != nil {
		return TaskPage{}, err
	}
	page := TaskPage{Tasks: out}
	if len(out) > limit {
		page.HasMore = true
		page.Tasks = out[:limit]
		page.NextCursor = EncodeCursor(page.Tasks[limit-1].Seq)
	}
	if page.Tasks == nil {
		page.Tasks = []taskqueue.Task{}
	}
	return page, nil
}

func (fs *FileStore) QueryAudit(q AuditQuery) (AuditPage, error) {
	limit := clampLimit(q.Limit, DefaultAuditLimit, MaxAuditLimit)
	cursor, err := DecodeCursor(q.Cursor)
	if err != nil {
		return AuditPage{}, err
	}
	hasCursor := q.Cursor != ""
	var out []AuditRecord
	err = fs.audit.query(func(seq uint64, data json.RawMessage) bool {
		if hasCursor && seq >= cursor {
			return true
		}
		var rec AuditRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return true
		}
		if !MatchAudit(rec, q) {
			return true
		}
		rec.Seq = seq
		out = append(out, rec)
		return len(out) < limit+1
	})
	if err != nil {
		return AuditPage{}, err
	}
	page := AuditPage{Entries: out}
	if len(out) > limit {
		page.HasMore = true
		page.Entries = out[:limit]
		page.NextCursor = EncodeCursor(page.Entries[limit-1].Seq)
	}
	if page.Entries == nil {
		page.Entries = []AuditRecord{}
	}
	return page, nil
}

// ClearTasks removes finalized task records for deviceID (or every device when
// deviceID is empty) from the task journal. Journal sequence numbers remain
// monotonic after the rewrite.
func (fs *FileStore) ClearTasks(deviceID string) error {
	j := fs.tasks
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.flushLocked(true); err != nil {
		return err
	}
	segs := listSegments(j.dir, j.prefix)
	var kept [][]byte
	removed := false
	for _, seg := range segs {
		data, err := os.ReadFile(seg.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var env envelope
			if err := json.Unmarshal(line, &env); err != nil {
				continue
			}
			var t taskqueue.Task
			if err := json.Unmarshal(env.Data, &t); err == nil && (deviceID == "" || t.DeviceID == deviceID) {
				removed = true
				continue
			}
			cp := append([]byte(nil), line...)
			kept = append(kept, cp)
		}
	}
	if !removed {
		return nil
	}
	if j.f != nil {
		if err := j.f.Close(); err != nil {
			return err
		}
		j.f = nil
		j.w = nil
	}
	tmpPath := filepath.Join(j.dir, ".tasks-rewrite.tmp")
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fileMode)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(tmp)
	for _, line := range kept {
		if _, err := w.Write(line); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return err
		}
	}
	if err := w.Flush(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	for _, seg := range segs {
		if err := os.Remove(seg.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(tmpPath, j.segmentPath(1)); err != nil {
		return err
	}
	j.seg = 1
	j.size = 0
	j.dirty = false
	return j.openSegment(1, false)
}

// LoadSnapshot reads the snapshot and normalizes legacy/terminal records into
// task history. Terminal tasks (including timed-out in-flight tasks from a
// previous process) are recorded once and omitted from the returned active set.
func (fs *FileStore) LoadSnapshot() (Snapshot, error) {
	empty := Snapshot{Version: HistoryVersion, Devices: []registry.Device{}, Tasks: []taskqueue.Task{}}
	if fs.cfg.SnapshotPath == "" {
		return empty, nil
	}
	data, err := os.ReadFile(fs.cfg.SnapshotPath)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return Snapshot{}, err
	}
	// Tasks finalized after the last snapshot may still appear as active in
	// the snapshot; history is authoritative, so drop those stale entries
	// instead of restoring (and re-running) them.
	finalized := make(map[string]bool)
	if len(snap.Tasks) > 0 {
		_ = fs.tasks.query(func(_ uint64, data json.RawMessage) bool {
			var t taskqueue.Task
			if json.Unmarshal(data, &t) == nil && t.TaskID != "" {
				finalized[t.TaskID] = true
			}
			return true
		})
	}
	var active []taskqueue.Task
	changed := snap.Version < HistoryVersion
	for _, t := range snap.Tasks {
		if t.Status.Terminal() {
			if !finalized[t.TaskID] {
				if err := fs.AppendTask(t); err != nil {
					return Snapshot{}, err
				}
			}
			changed = true
			continue
		}
		if finalized[t.TaskID] {
			changed = true
			continue
		}
		active = append(active, t)
	}
	if active == nil {
		active = []taskqueue.Task{}
	}
	normalized := Snapshot{Version: HistoryVersion, Devices: snap.Devices, Tasks: active}
	if normalized.Devices == nil {
		normalized.Devices = []registry.Device{}
	}
	if changed {
		if err := fs.tasks.flush(true); err != nil {
			return Snapshot{}, err
		}
		if err := fs.SaveSnapshot(normalized); err != nil {
			return Snapshot{}, err
		}
	}
	return normalized, nil
}

// SaveSnapshot atomically replaces the snapshot file.
func (fs *FileStore) SaveSnapshot(snap Snapshot) error {
	if fs.cfg.SnapshotPath == "" {
		return nil
	}
	snap.Version = HistoryVersion
	if snap.Devices == nil {
		snap.Devices = []registry.Device{}
	}
	if snap.Tasks == nil {
		snap.Tasks = []taskqueue.Task{}
	}
	fs.snap.Lock()
	defer fs.snap.Unlock()
	dir := filepath.Dir(fs.cfg.SnapshotPath)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".droidmux-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, fs.cfg.SnapshotPath); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
