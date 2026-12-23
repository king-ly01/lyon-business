package sharing

import (
	"context"
	"errors"
	"os"
	"time"
)

type Mode string

const (
	ModeHost   Mode = "host"
	ModeClient Mode = "client"
)

type Link struct {
	Mode       Mode
	Host       *Host
	Client     *AttachClient
	Descriptor Descriptor
}

// AcquireOrAttach hosts sessionID in this process, or attaches to the live
// process already hosting it. A crashed predecessor's descriptor is replaced;
// a live host lock holder is never replaced.
func AcquireOrAttach(ctx context.Context, sessionID string, probeTimeout time.Duration, makeHost func() (*Host, error)) (*Link, error) {
	var link Link
	if probeTimeout <= 0 {
		probeTimeout = time.Second
	}
	err := WithSessionLock(sessionID, func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		lock, err := tryAcquireHostLockLocked(dir, sessionID)
		if errors.Is(err, ErrHostLockHeld) {
			// Another live process owns the session: attach, or fail without touching its files.
			d, err := LoadDescriptorLocked(dir, sessionID)
			if err != nil {
				return ErrHostLockHeld
			}
			probe, cancel := context.WithTimeout(ctx, probeTimeout)
			snap, alive := ProbeDescriptor(probe, d)
			cancel()
			if err := ctx.Err(); err != nil {
				return err
			}
			if !alive || d.SessionID != sessionID {
				return ErrHostLockHeld
			}
			client := NewAttachClient(d)
			if snap != nil {
				client.setHostInfo(snap.HostVersion, snap.HostPID)
				if snap.TotalUsage != nil {
					client.setTotalUsage(*snap.TotalUsage)
				}
			}
			link = Link{Mode: ModeClient, Client: client, Descriptor: d}
			return nil
		}
		if err != nil {
			return err
		}
		// This process owns the host lock from here on; every failure releases it
		// until the new host takes ownership.
		if err := os.Remove(descriptorPath(dir, sessionID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			releaseLockFile(lock)
			return err
		}
		h, err := makeHost()
		if err != nil {
			releaseLockFile(lock)
			return err
		}
		if h == nil {
			releaseLockFile(lock)
			return errors.New("host factory returned no host")
		}
		if h.SessionID() != sessionID {
			releaseLockFile(lock)
			link = Link{Mode: ModeHost, Host: h}
			return errors.New("host session ID mismatch")
		}
		h.setHostLock(lock)
		link = Link{Mode: ModeHost, Host: h, Descriptor: h.Descriptor()}
		return SaveDescriptorLocked(dir, link.Descriptor)
	})
	if err != nil {
		// Close acquires the session lock, so clean up only after releasing it.
		if link.Host != nil {
			link.Host.Close()
		}
		return nil, err
	}
	return &link, nil
}
