package logs

import (
	"bufio"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Backlog says how much of a file's end to replay when a tail starts.
type Backlog struct {
	Bytes int64
	Lines int
}

// FileTail follows a log file that another process appends to (poll based, survives truncation). It lets a service
// keep writing while orbit is closed and be re-read when it comes back.
type FileTail struct {
	path     string
	onLine   func(string)
	interval time.Duration

	mu      sync.Mutex // serialises reads: the ticker and Stop
	offset  int64
	pending string
	stop    chan struct{}
	done    chan struct{}
}

func NewFileTail(path string, onLine func(string)) *FileTail {
	return &FileTail{path: path, onLine: onLine, interval: 50 * time.Millisecond}
}

const (
	maxLineLen   = 16_384
	maxTailChunk = 64 * 1024
)

// Start begins following. With a backlog it first replays the end of the file and continues from there; without
// one it starts at the beginning.
func (t *FileTail) Start(backlog *Backlog) {
	t.mu.Lock()
	if backlog != nil {
		if f, err := os.Open(t.path); err == nil {
			if st, err := f.Stat(); err == nil && st.Size() > 0 {
				size := st.Size()
				start := max(int64(0), size-backlog.Bytes)
				buf := make([]byte, size-start)
				n, _ := f.ReadAt(buf, start)
				raw := string(buf[:n])
				if start > 0 {
					if nl := strings.IndexByte(raw, '\n'); nl >= 0 {
						raw = raw[nl+1:]
					}
				}
				raw = strings.TrimSuffix(raw, "\n")
				var lines []string
				if raw != "" {
					lines = strings.Split(raw, "\n")
					if backlog.Lines > 0 && len(lines) > backlog.Lines {
						lines = lines[len(lines)-backlog.Lines:]
					}
				}
				t.offset = size
				f.Close()
				for _, l := range lines {
					t.onLine(l)
				}
			} else {
				f.Close()
			}
		}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	t.stop = stop
	t.done = done
	t.mu.Unlock()
	go func() {
		defer close(done)
		tick := time.NewTicker(t.interval)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				t.read()
			}
		}
	}()
}

// StartAt begins following at offset, without replaying anything before it.
func (t *FileTail) StartAt(offset int64) {
	t.mu.Lock()
	t.offset = offset
	t.mu.Unlock()
	t.Start(nil)
}

func (t *FileTail) read() {
	t.mu.Lock()
	defer t.mu.Unlock()
	f, err := os.Open(t.path)
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return
	}
	if st.Size() < t.offset {
		t.offset = 0 // truncated
		t.pending = ""
	}
	if st.Size() == t.offset {
		return
	}
	buf := make([]byte, min(st.Size()-t.offset, int64(maxTailChunk)))
	for t.offset < st.Size() {
		want := min(st.Size()-t.offset, int64(len(buf)))
		n, rerr := f.ReadAt(buf[:want], t.offset)
		if n > 0 {
			t.offset += int64(n)
			t.pending += string(buf[:n])
			for {
				nl := strings.IndexByte(t.pending, '\n')
				if nl == -1 {
					if len(t.pending) > maxLineLen {
						t.onLine(strings.ToValidUTF8(t.pending[:maxLineLen], string(utf8.RuneError)))
						t.pending = t.pending[maxLineLen:]
						continue
					}
					break
				}
				t.onLine(t.pending[:nl])
				t.pending = t.pending[nl+1:]
			}
		}
		if n == 0 || (rerr != nil && rerr != io.EOF) {
			break
		}
	}
}

// Stop ends the following. With drain it first reads what is left, including a last line without a newline.
func (t *FileTail) Stop(drain bool) {
	t.mu.Lock()
	stop, done := t.stop, t.done
	t.stop = nil
	t.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
	if !drain {
		return
	}
	t.read()
	t.mu.Lock()
	rest := t.pending
	t.pending = ""
	t.mu.Unlock()
	if rest != "" {
		t.onLine(strings.ToValidUTF8(rest, string(utf8.RuneError)))
	}
}

// PipeLines splits a byte stream into lines and calls onLine for each, until the stream ends.
func PipeLines(r io.Reader, onLine func(string)) {
	if r == nil {
		return
	}
	br := bufio.NewReaderSize(r, 32*1024)
	var buf strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] == '\n' {
				buf.Write(chunk[:len(chunk)-1])
				onLine(strings.ToValidUTF8(buf.String(), string(utf8.RuneError)))
				buf.Reset()
			} else {
				buf.Write(chunk)
				for buf.Len() > maxLineLen {
					s := buf.String()
					onLine(strings.ToValidUTF8(s[:maxLineLen], string(utf8.RuneError)))
					buf.Reset()
					buf.WriteString(s[maxLineLen:])
				}
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			break
		}
	}
	if buf.Len() > 0 {
		onLine(strings.ToValidUTF8(buf.String(), string(utf8.RuneError)))
	}
}
