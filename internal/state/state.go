// Package state is what orbit remembers on disk about a project: the per-project state directory, the services it
// launched (so a later session can pick them up) and the lock that says which orbit has the project open.
package state

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
)

// SavedService is what orbit remembers about a service it launched.
type SavedService struct {
	// Pid is the process services' group leader
	Pid int `json:"pid,omitempty"`
	// StartTime is the start time of Pid (guards against pid reuse)
	StartTime int64 `json:"startTime,omitempty"`
	StartedAt int64 `json:"startedAt"`
}

type Saved struct {
	Services map[string]SavedService `json:"services"`
}

var unsafeName = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

// Dir is the per-project directory for logs, pids and the lock: <state base>/orbit/<name>-<hash of root>
// (~/.local/state, %LOCALAPPDATA% on Windows).
func Dir(cfg *config.OrbitConfig) string { return DirOf(cfg.Root, cfg.Name) }

// DirOf is Dir for a project known only by its root and name, as it is before its configuration is loaded.
func DirOf(root, name string) string {
	sum := sha1.Sum([]byte(root))
	dir := unsafeName.ReplaceAllString(name+"-"+hex.EncodeToString(sum[:])[:8], "-")
	return filepath.Join(platform.StateBase(), "orbit", dir)
}

// DirsOfRoot are the state dirs of the project at root under any name.
func DirsOfRoot(root string) []string {
	sum := sha1.Sum([]byte(root))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	base := filepath.Join(platform.StateBase(), "orbit")
	entries, _ := os.ReadDir(base)
	var out []string
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), suffix) {
			out = append(out, filepath.Join(base, e.Name()))
		}
	}
	return out
}

// AllDirs are the state dirs of every project orbit has ever kept state for.
func AllDirs() []string {
	base := filepath.Join(platform.StateBase(), "orbit")
	entries, _ := os.ReadDir(base)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(base, e.Name()))
		}
	}
	return out
}

// ReadProfiles is the selection of profiles saved for the project in dir; ok is false when none was ever saved
// (a saved empty selection means "no profiles").
func ReadProfiles(dir string) (names []string, ok bool) {
	data, err := os.ReadFile(filepath.Join(dir, "profiles.json"))
	if err != nil {
		return nil, false
	}
	if json.Unmarshal(data, &names) != nil {
		return nil, false
	}
	return names, true
}

// WriteProfiles saves the selection of profiles of the project in dir. Like Write, it is best effort.
func WriteProfiles(dir string, names []string) {
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	if names == nil {
		names = []string{}
	}
	data, err := json.Marshal(names)
	if err != nil {
		return
	}
	_ = writeAtomic(dir, "profiles.json", data)
}

// SavedProfiles is the lookup LoadOptions.SavedProfiles wants.
func SavedProfiles(root, name string) ([]string, bool) { return ReadProfiles(DirOf(root, name)) }

// ProcFiles are the files a process service writes: its output, its errors and its exit code.
type ProcFiles struct {
	Out  string
	Err  string
	Exit string
}

func Files(dir, service string) ProcFiles {
	safe := unsafeName.ReplaceAllString(service, "-")
	if safe == "" || safe == "." || safe == ".." {
		sum := sha1.Sum([]byte(service))
		safe = "_" + hex.EncodeToString(sum[:])[:8]
	} else if safe != service {
		// `a b` and `a-b` must not share their files
		sum := sha1.Sum([]byte(service))
		safe += "-" + hex.EncodeToString(sum[:])[:8]
	}
	base := filepath.Join(dir, "logs", safe)
	return ProcFiles{Out: base + ".out.log", Err: base + ".err.log", Exit: base + ".exit"}
}

// Read returns the saved state of a project; an empty one when there is none or it is unreadable.
func Read(dir string) Saved {
	s := Saved{Services: map[string]SavedService{}}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		return s
	}
	var raw Saved
	if json.Unmarshal(data, &raw) != nil || raw.Services == nil {
		return s
	}
	return raw
}

// Write saves the state atomically. It is best effort: orbit keeps working without it.
func Write(dir string, s Saved) {
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = writeAtomic(dir, "state.json", data)
}

func writeAtomic(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ReadLock is the pid of the live orbit that holds the project, or 0.
func ReadLock(dir string) int {
	if pid := lockPid(dir); platform.PidAlive(pid) {
		return pid
	}
	return 0
}

var (
	locksMu sync.Mutex
	// locks are the orbit.lock files this process holds, by state directory
	locks = map[string]*os.File{}
)

// UnknownHolder is what AcquireLock returns when the lock is held but its holder has not written its pid yet.
const UnknownHolder = -1

// AcquireLock takes the per-project lock. It returns the pid of the orbit that already holds it, or 0 when we got it.
//
// The lock is an OS file lock on orbit.lock (so two orbits starting at once cannot both get it, and it goes away
// with its holder); the file also carries the holder's pid so others can name it. It is best effort: when the
// state directory cannot be written or locked, orbit runs without it.
func AcquireLock(dir string) int {
	locksMu.Lock()
	if locks[dir] != nil {
		locksMu.Unlock()
		return 0
	}
	locksMu.Unlock()
	if os.MkdirAll(dir, 0o700) != nil {
		return 0
	}
	f, err := os.OpenFile(filepath.Join(dir, "orbit.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0
	}
	for attempt := 0; ; attempt++ {
		ok, err := platform.TryLockFile(f)
		if err != nil {
			f.Close()
			return 0
		}
		if ok {
			break
		}
		// held: the holder writes its pid right after locking; ignore a stale dead pid from an earlier crash
		if pid := lockPid(dir); pid > 0 && pid != os.Getpid() && platform.PidAlive(pid) {
			f.Close()
			return pid
		}
		if attempt == 20 {
			f.Close()
			return UnknownHolder
		}
		time.Sleep(50 * time.Millisecond)
	}
	// an orbit that only writes its pid (an older build) still holds the project while it lives
	if holder := ReadLock(dir); holder != 0 && holder != os.Getpid() {
		platform.UnlockFile(f)
		f.Close()
		return holder
	}
	// Write new PID at offset 0 before truncating any trailing bytes so concurrent readers never observe an empty file.
	pidBytes := []byte(strconv.Itoa(os.Getpid()))
	if _, err := f.WriteAt(pidBytes, 0); err == nil {
		_ = f.Truncate(int64(len(pidBytes)))
	}
	locksMu.Lock()
	if locks[dir] != nil {
		locksMu.Unlock()
		platform.UnlockFile(f)
		f.Close()
		return 0
	}
	locks[dir] = f
	locksMu.Unlock()
	return 0
}

// ReleaseLock gives the lock back, if it is ours.
func ReleaseLock(dir string) {
	locksMu.Lock()
	defer locksMu.Unlock()
	f := locks[dir]
	if f == nil {
		return
	}
	delete(locks, dir)
	// emptied, not removed: an orbit waiting on the old file would lock one nobody else can find any more
	f.Truncate(0)
	platform.UnlockFile(f)
	f.Close()
}

// lockPid is the pid written in orbit.lock, alive or not, or 0.
func lockPid(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "orbit.lock"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}
