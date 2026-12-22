package store

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

const MaxToolOutputBytes = 4 << 20

var outputID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ValidToolOutputID(id string) bool {
	return outputID.MatchString(id) && filepath.IsLocal(id+".log")
}

func outputRoot(dir, session string, create bool) (*os.Root, error) {
	if dir == "" || !backgroundSession.MatchString(session) || !filepath.IsLocal(session) {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"tool-outputs", session} {
		dir = filepath.Join(dir, name)
		if create {
			if runtime.GOOS == "windows" {
				err = mkdirPrivate(dir)
			} else {
				err = root.Mkdir(name, 0700)
			}
			if err != nil && !errors.Is(err, os.ErrExist) {
				root.Close()
				return nil, err
			}
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() || !privateMode(dir, info, 0700) {
			root.Close()
			return nil, os.ErrPermission
		}
		next, err := root.OpenRoot(name)
		root.Close()
		if err != nil {
			return nil, err
		}
		got, err := next.Stat(".")
		if err != nil || !os.SameFile(info, got) || !privateMode(dir, got, 0700) {
			next.Close()
			return nil, os.ErrPermission
		}
		root = next
	}
	return root, nil
}

func SaveToolOutput(dir, session, text string) (string, error) {
	if len(text) > MaxToolOutputBytes {
		return "", os.ErrInvalid
	}
	r, err := outputRoot(dir, session, true)
	if err != nil {
		return "", err
	}
	defer r.Close()
	id := "out-" + rand.Text()
	name := id + ".log"
	f, err := r.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|noFollow, 0600)
	if err != nil {
		return "", err
	}
	if err = CheckPrivateFile(f); err == nil {
		_, err = io.WriteString(f, text)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = r.Remove(name)
		return "", err
	}
	return id, nil
}

func ReadToolOutput(dir, session, id string) ([]byte, error) {
	if !ValidToolOutputID(id) {
		return nil, os.ErrInvalid
	}
	r, err := outputRoot(dir, session, false)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	name := id + ".log"
	info, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	f, err := r.OpenFile(name, ReadNoFollow, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil || !os.SameFile(info, got) || CheckPrivateFile(f) != nil {
		return nil, os.ErrPermission
	}
	if got.Size() > MaxToolOutputBytes {
		return nil, os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxToolOutputBytes+1))
	if len(data) > MaxToolOutputBytes {
		return nil, os.ErrInvalid
	}
	return data, err
}
