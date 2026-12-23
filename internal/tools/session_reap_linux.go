package tools

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"golang.org/x/sys/unix"
)

const (
	sessionExpiry       = 7 * 24 * time.Hour
	sessionScanLimit    = 64
	sessionReceiptLimit = 16 << 10
	sessionDirFlags     = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

var sessionName = regexp.MustCompile(`^lyon-business-session-[0-9]{1,10}$`)

// Birth time distinguishes reused inodes after a crash. On filesystems that
// cannot supply it, leave cleanup to the live owner's directory handle.
type sessionIdentity struct {
	Dev, Ino uint64
	Birth    unix.StatxTimestamp
	UID      uint32
	Mode     uint16
}

func sessionStat(fd int, name string) (sessionIdentity, time.Time, bool) {
	const mask = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_UID | unix.STATX_INO | unix.STATX_BTIME | unix.STATX_MTIME
	var st unix.Statx_t
	if unix.Statx(fd, name, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, mask, &st) != nil || st.Mask&mask != mask {
		return sessionIdentity{}, time.Time{}, false
	}
	return sessionIdentity{unix.Mkdev(st.Dev_major, st.Dev_minor), st.Ino, st.Btime, st.Uid, st.Mode}, time.Unix(st.Mtime.Sec, int64(st.Mtime.Nsec)), true
}

func (id sessionIdentity) privateDir() bool {
	return id.Mode == unix.S_IFDIR|0700 && id.UID == uint32(os.Geteuid())
}

type sessionReceipt struct {
	Base, Name  string
	Parent, Dir sessionIdentity
	PID         int32
	Created     int64
}

func sessionContains(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// Walk from / without following even intermediate symlinks. Never chmod or
// repair an existing config directory: it may not belong to this program.
func sessionStore(ws string) *os.File {
	cfg, err := config.ConfigDir()
	if err != nil || !filepath.IsAbs(cfg) || !filepath.IsAbs(ws) || sessionContains(ws, cfg) || sessionContains(cfg, ws) {
		return nil
	}
	if real, err := filepath.EvalSymlinks(ws); err != nil || real != ws {
		return nil
	}
	store := filepath.Join(cfg, "session-temps")
	fd, err := unix.Open("/", sessionDirFlags|unix.O_PATH, 0)
	if err != nil {
		return nil
	}
	path := "/"
	for _, part := range strings.Split(store[1:], "/") {
		path = filepath.Join(path, part)
		flags := sessionDirFlags | unix.O_PATH
		if path == store {
			flags = sessionDirFlags | unix.O_RDONLY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if err == unix.ENOENT && unix.Mkdirat(fd, part, 0700) == nil {
			next, err = unix.Openat(fd, part, flags, 0)
		}
		unix.Close(fd)
		if err != nil {
			return nil
		}
		fd = next
		if path == filepath.Dir(cfg) {
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
				unix.Close(fd)
				return nil
			}
		}
		if path == cfg || path == store {
			id, _, ok := sessionStat(fd, "")
			if !ok || !id.privateDir() {
				unix.Close(fd)
				return nil
			}
		}
	}
	return os.NewFile(uintptr(fd), store)
}

// Both writers and reapers hold the receipt lock. A live owner remains
// protected even when the reaper is in a different PID namespace.
func lockSessionReceipt(store *os.File, name string, flags int) *os.File {
	fd, err := unix.Openat(int(store.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0600)
	if err != nil {
		return nil
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size > sessionReceiptLimit || unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		unix.Close(fd)
		return nil
	}
	return os.NewFile(uintptr(fd), name)
}

func unlinkSessionReceipt(store, file *os.File) {
	var held, current unix.Stat_t
	fd := int(store.Fd())
	if unix.Fstat(int(file.Fd()), &held) == nil && unix.Fstatat(fd, file.Name(), &current, unix.AT_SYMLINK_NOFOLLOW) == nil && current.Dev == held.Dev && current.Ino == held.Ino {
		_ = unix.Unlinkat(fd, file.Name(), 0)
	}
}

func trackSessionTemp(key tempKey, t ownedTemp) func() {
	name := filepath.Base(t.path)
	if !filepath.IsAbs(key.base) || key.base != filepath.Dir(t.path) || !sessionName.MatchString(name) {
		return nil
	}
	base, err := unix.Openat2(unix.AT_FDCWD, key.base, &unix.OpenHow{Flags: sessionDirFlags | unix.O_PATH, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil
	}
	defer unix.Close(base)
	parent, _, ok := sessionStat(base, "")
	// Shared bases such as /tmp must prevent other users renaming our entries.
	if !ok || (parent.UID != 0 && parent.UID != uint32(os.Geteuid())) ||
		(parent.Mode&0022 != 0 && parent.Mode&unix.S_ISVTX == 0) {
		return nil
	}
	dir, _, ok := sessionStat(int(t.dir.Fd()), "")
	if !ok || !dir.privateDir() {
		return nil
	}
	if current, _, ok := sessionStat(base, name); !ok || current != dir {
		return nil
	}
	store := sessionStore(key.workspace)
	if store == nil {
		return nil
	}
	if sessionContains(filepath.Dir(store.Name()), key.base) || sessionContains(t.path, store.Name()) {
		store.Close()
		return nil
	}
	reapSessionTemps(store, base, key, parent, time.Now())
	receipt := sessionReceipt{key.base, name, parent, dir, int32(os.Getpid()), time.Now().UnixNano()}
	data, err := json.Marshal(receipt)
	if err != nil || len(data) > sessionReceiptLimit {
		store.Close()
		return nil
	}
	file := lockSessionReceipt(store, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if file == nil {
		store.Close()
		return nil
	}
	forget := func() {
		unlinkSessionReceipt(store, file)
		file.Close()
		store.Close()
	}
	if _, err := file.Write(data); err != nil {
		forget()
		return nil
	}
	return forget
}

func reapSessionTemps(store *os.File, base int, key tempKey, parent sessionIdentity, now time.Time) {
	names, err := store.Readdirnames(sessionScanLimit)
	if err != nil {
		return
	}
	cutoff := now.Add(-sessionExpiry)
	budget := 1024
	for _, name := range names {
		if budget <= 0 {
			return
		}
		if !sessionName.MatchString(name) {
			continue
		}
		path := filepath.Join(key.base, name)
		if sessionContains(path, key.workspace) || sessionContains(path, store.Name()) {
			continue
		}
		file := lockSessionReceipt(store, name, unix.O_RDONLY)
		if file == nil {
			continue
		}
		if r, ok := expiredSession(file, key.base, parent, cutoff); ok && removeSessionDir(base, name, r.Dir, cutoff, &budget, 0) {
			unlinkSessionReceipt(store, file)
		}
		file.Close()
	}
}

func expiredSession(file *os.File, base string, parent sessionIdentity, cutoff time.Time) (sessionReceipt, bool) {
	var r sessionReceipt
	info, err := file.Stat()
	if err != nil || info.ModTime().After(cutoff) || info.ModTime().Unix() <= 0 {
		return r, false
	}
	data, err := io.ReadAll(io.LimitReader(file, sessionReceiptLimit+1))
	if err != nil || len(data) > sessionReceiptLimit || json.Unmarshal(data, &r) != nil {
		return r, false
	}
	return r, r.Name == file.Name() && r.Base == base && r.Parent == parent && r.Dir.privateDir() &&
		r.Created > 0 && !time.Unix(0, r.Created).After(cutoff) &&
		r.PID > 0 && unix.Kill(int(r.PID), 0) == unix.ESRCH
}

// Never pass a checked pathname to RemoveAll. Descend via pinned directory
// descriptors, refusing mount crossings and unlinking symlinks only as leaves.
func removeSessionDir(parent int, name string, want sessionIdentity, cutoff time.Time, budget *int, depth int) bool {
	if depth > 32 || *budget <= 0 {
		return false
	}
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: sessionDirFlags | unix.O_RDONLY, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return false
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	id, modified, ok := sessionStat(fd, "")
	if !ok || id != want || (depth == 0 && (modified.After(cutoff) || modified.Unix() <= 0)) {
		return false
	}
	names, err := dir.Readdirnames(*budget + 1)
	*budget -= len(names)
	if *budget < 0 || (err != nil && err != io.EOF) {
		return false
	}
	for _, child := range names {
		entry, _, ok := sessionStat(fd, child)
		if !ok {
			return false
		}
		if entry.Mode&unix.S_IFMT == unix.S_IFDIR {
			if !removeSessionDir(fd, child, entry, cutoff, budget, depth+1) {
				return false
			}
		} else if unix.Unlinkat(fd, child, 0) != nil {
			return false
		}
	}
	current, _, ok := sessionStat(parent, name)
	return ok && current == id && unix.Unlinkat(parent, name, unix.AT_REMOVEDIR) == nil
}
