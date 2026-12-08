package stats

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultDir is where the recorder appends events when the config names no
	// directory.
	DefaultDir = "~/.llm-proxy/stats"

	// DefaultFlushEvery bounds how long an event may sit in the buffer.
	DefaultFlushEvery = time.Second
	// DefaultSyncEvery bounds how long written bytes may stay unsynced.
	DefaultSyncEvery = 10 * time.Second
	// defaultQueue is how many events may wait for the writer.
	defaultQueue = 8192
	// droppedReportEvery throttles the "queue full" warning.
	droppedReportEvery = time.Minute
)

// Options configures one recorder.
type Options struct {
	// Dir is the directory holding stats-YYYY-MM-DD.jsonl files.
	Dir string
	// FlushEvery bounds buffered time; SyncEvery bounds fsync latency.
	FlushEvery time.Duration
	SyncEvery  time.Duration
	// QueueSize bounds events waiting in memory.
	QueueSize int
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
}

func (o Options) normalized() Options {
	if o.Dir == "" {
		o.Dir = DefaultDir
	}
	if o.FlushEvery <= 0 {
		o.FlushEvery = DefaultFlushEvery
	}
	if o.SyncEvery <= 0 {
		o.SyncEvery = DefaultSyncEvery
	}
	if o.QueueSize <= 0 {
		o.QueueSize = defaultQueue
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Recorder appends events to daily jsonl files.
//
// Writes never block the caller: Record enqueues and returns. One goroutine
// owns the file, so day rollover and fsync are serialized without a lock on the
// request path.
type Recorder struct {
	dir        string
	flushEvery time.Duration
	syncEvery  time.Duration
	now        func() time.Time
	ch         chan Event
	done       chan struct{}
	closeOnce  sync.Once
	wg         sync.WaitGroup

	mu     sync.RWMutex
	closed bool
	// resolvedDir is the expanded directory, filled on first write so a
	// read-only home does not fail the proxy at startup.
	resolvedDir string

	dropped atomic.Uint64
	written atomic.Uint64
	failed  atomic.Uint64
}

// NewRecorder prepares a recorder. It does not touch the filesystem: the
// directory is created on the first event, so a proxy that never sees traffic
// leaves no files behind.
func NewRecorder(opts Options) *Recorder {
	o := opts.normalized()
	r := &Recorder{
		dir:        o.Dir,
		flushEvery: o.FlushEvery,
		syncEvery:  o.SyncEvery,
		now:        o.Now,
		ch:         make(chan Event, o.QueueSize),
		done:       make(chan struct{}),
	}
	r.wg.Add(1)
	go r.run()
	return r
}

// Record enqueues one event. It never blocks and never returns an error: a full
// queue drops the event and is reported on the next flush window.
func (r *Recorder) Record(event Event) {
	if r == nil {
		return
	}
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return
	}
	select {
	case r.ch <- event:
	default:
		r.dropped.Add(1)
	}
}

// Dropped reports how many events were dropped because the queue was full.
func (r *Recorder) Dropped() uint64 { return r.dropped.Load() }

// Written reports how many events reached the file.
func (r *Recorder) Written() uint64 { return r.written.Load() }

// Failed reports how many events could not be written (bad directory, disk
// error). A failure disables no request; the proxy keeps serving.
func (r *Recorder) Failed() uint64 { return r.failed.Load() }

// Dir reports the expanded directory, creating nothing.
func (r *Recorder) Dir() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.resolvedDir != "" {
		return r.resolvedDir
	}
	return r.dir
}

// Close drains the queue, flushes, syncs, and stops the writer.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		close(r.ch)
		<-r.done
		r.wg.Wait()
	})
	return nil
}

// run is the single writer. It owns the file handle, the buffer, and the day
// rollover.
func (r *Recorder) run() {
	defer r.wg.Done()
	defer close(r.done)

	flush := time.NewTicker(r.flushEvery)
	defer flush.Stop()
	sync := time.NewTicker(r.syncEvery)
	defer sync.Stop()
	report := time.NewTicker(droppedReportEvery)
	defer report.Stop()

	var sink *recorderSink
	defer func() {
		if sink != nil {
			sink.close()
		}
	}()

	for {
		select {
		case event, ok := <-r.ch:
			if !ok {
				if sink != nil {
					sink.drain()
				}
				return
			}
			sink = r.write(sink, event)
		case <-flush.C:
			if sink != nil {
				sink.flush()
			}
		case <-sync.C:
			if sink != nil {
				sink.sync()
			}
		case <-report.C:
			r.reportDropped()
		}
	}
}

// write appends one event, rolling the file over when the local day changes.
func (r *Recorder) write(sink *recorderSink, event Event) *recorderSink {
	now := r.now()
	sink = r.ensureSink(sink, now)
	if sink == nil {
		r.failed.Add(1)
		return nil
	}
	if err := sink.append(event); err != nil {
		r.failed.Add(1)
		fmt.Fprintf(os.Stderr, "warning: write stats event: %v\n", err)
		return sink
	}
	r.written.Add(1)
	return sink
}

// ensureSink opens today's file, replacing sink when the day changed.
func (r *Recorder) ensureSink(sink *recorderSink, now time.Time) *recorderSink {
	day := now.Format(dayLayout)
	if sink != nil && sink.day == day {
		return sink
	}
	if sink != nil {
		sink.close()
	}
	dir, err := r.ensureDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: stats directory unavailable: %v\n", err)
		return nil
	}
	path := filepath.Join(dir, fileName(day))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: open stats file: %v\n", err)
		return nil
	}
	return &recorderSink{file: file, buffer: bufio.NewWriterSize(file, 64<<10), day: day, path: path}
}

// ensureDir expands and creates the stats directory once.
func (r *Recorder) ensureDir() (string, error) {
	r.mu.RLock()
	resolved := r.resolvedDir
	r.mu.RUnlock()
	if resolved != "" {
		return resolved, nil
	}
	expanded, err := expandPath(r.dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(expanded, 0o755); err != nil {
		return "", err
	}
	r.mu.Lock()
	r.resolvedDir = expanded
	r.mu.Unlock()
	return expanded, nil
}

func (r *Recorder) reportDropped() {
	if dropped := r.dropped.Swap(0); dropped > 0 {
		fmt.Fprintf(os.Stderr, "warning: stats queue full, dropped %d events\n", dropped)
	}
}

// dayLayout is the file-name date; fileName and dayLayout must agree.
const dayLayout = "2006-01-02"

// fileName is the per-day jsonl name.
func fileName(day string) string { return "stats-" + day + ".jsonl" }

// recorderSink is the open day file and its buffer.
type recorderSink struct {
	file   *os.File
	buffer *bufio.Writer
	day    string
	path   string
	closed bool
}

// append encodes one event as a compact single line.
func (s *recorderSink) append(event Event) error {
	if s.closed {
		return errors.New("stats file closed")
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err := s.buffer.Write(encoded); err != nil {
		return err
	}
	return s.buffer.WriteByte('\n')
}

// drain writes everything buffered into the file handle.
func (s *recorderSink) drain() {
	if s == nil || s.closed {
		return
	}
	if err := s.buffer.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: flush stats: %v\n", err)
	}
}

// flush pushes buffered bytes to the OS.
func (s *recorderSink) flush() { s.drain() }

// sync pushes written bytes to the device.
func (s *recorderSink) sync() {
	if s == nil || s.closed {
		return
	}
	s.drain()
	if err := s.file.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: sync stats: %v\n", err)
	}
}

// close flushes, syncs, and closes the file.
func (s *recorderSink) close() {
	if s == nil || s.closed {
		return
	}
	s.sync()
	s.closed = true
	if err := s.file.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: close stats: %v\n", err)
	}
}
