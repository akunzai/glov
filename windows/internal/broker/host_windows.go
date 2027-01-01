package broker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/hcs"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// PipeSDDL is the broker pipe's security descriptor: owned by and fully
// accessible to LocalSystem, read/write for authenticated users without
// FILE_CREATE_PIPE_INSTANCE (0x12019b), so nobody else can add server
// instances.
const PipeSDDL = "O:SYD:P(A;;GA;;;SY)(A;;0x12019b;;;AU)"

// HCSSystems is Systems on the Host Compute Service.
type HCSSystems struct{}

func (HCSSystems) Create(id string, vm VM) (System, error) {
	sys, err := hcs.Create(id, vm.Document())
	if err != nil {
		return nil, err
	}
	return hcsSystem{sys}, nil
}

func (HCSSystems) Open(id string) (System, error) {
	sys, err := hcs.Open(id)
	if e, ok := errors.AsType[*hcs.Error](err); ok && (e.HR == hcs.SystemNotFound || e.HR == hcs.SystemNotFoundOld) || ended(err) {
		return nil, ErrNoSystem
	}
	if err != nil {
		return nil, err
	}
	return hcsSystem{sys}, nil
}

type hcsSystem struct{ *hcs.System }

// State is "", as for a system that has just ended, too when HCS says so with
// an error.
func (s hcsSystem) State() (string, error) {
	state, err := s.System.State()
	if ended(err) {
		return "", nil
	}
	return state, err
}

func ended(err error) bool {
	e, ok := errors.AsType[*hcs.Error](err)
	return ok && (e.HR == hcs.SystemAlreadyStopped || e.HR == hcs.SystemAlreadyStoppedOld)
}

func (s hcsSystem) Stats() (Stats, error) {
	doc, err := s.Properties(`{"PropertyTypes":["Statistics"]}`)
	if err != nil {
		return Stats{}, err
	}
	var p struct {
		Statistics struct {
			Processor struct{ TotalRuntime100ns uint64 }
		}
	}
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		return Stats{}, fmt.Errorf("statistics %q: %w", doc, err)
	}
	return Stats{CPUTime100ns: p.Statistics.Processor.TotalRuntime100ns}, nil
}

// Listen creates the broker's pipe.
func Listen() (net.Listener, error) {
	return winio.ListenPipe(PipeName, &winio.PipeConfig{SecurityDescriptor: PipeSDDL})
}

// Serve answers connections on ln until ctx ends or ln fails.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, winio.ErrPipeListenerClosed) || errors.Is(err, net.ErrClosed) {
				return ctx.Err()
			}
			return err
		}
		wg.Go(func() { s.serveConn(ctx, c) })
	}
}

func (s *Server) serveConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	sid, session, err := winsec.PipeClient(c)
	if err != nil {
		slog.Warn("connection refused: caller unknown", "err", err)
		return
	}
	home, err := UserHome(sid)
	if err != nil {
		slog.Warn("connection refused", "user", sid, "err", err)
		return
	}
	methods, end := s.Methods(Caller{SID: sid, Session: session,
		OpenDisk: func(storage, path string) (string, func(), error) {
			if storage != "" {
				return openStorageDisk(c, sid, storage, path, diskExts)
			}
			return openDisk(c, sid, filepath.Join(home, "vms"), path, diskExts)
		},
		// Windows' install image lies in glovd's cache, where VMs share it.
		OpenMedia: func(path string) (string, func(), error) { return openDisk(c, sid, home, path, mediaExts) },
	})
	defer end()
	conn := proto.NewConn(c)
	if err := methods.Serve(ctx, conn); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		slog.Debug("connection ended", "user", sid, "err", err)
	}
}

// UserHome is user sid's glov home, whose vms folder their VM disks lie in
// unless vm.create names another storage folder: the GLOV_HOME user environment variable if set, or else glov under
// their local application data folder.
func UserHome(sid string) (string, error) {
	if k, err := registry.OpenKey(registry.USERS, sid+`\Environment`, registry.QUERY_VALUE); err == nil {
		v, _, err := k.GetStringValue("GLOV_HOME")
		k.Close()
		if err == nil && v != "" {
			if strings.Contains(v, "%") || !filepath.IsAbs(v) {
				return "", fmt.Errorf("GLOV_HOME %q: want an absolute path without variables", v)
			}
			return filepath.Clean(v), nil
		}
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\`+sid, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf("profile of %s: %w", sid, err)
	}
	defer k.Close()
	profile, _, err := k.GetStringValue("ProfileImagePath")
	if err != nil {
		return "", fmt.Errorf("profile of %s: %w", sid, err)
	}
	return filepath.Join(profile, `AppData\Local\glov`), nil
}

// diskExts and mediaExts are what vm.create's disks and install media are
// named.
var (
	diskExts  = []string{".vhdx", ".vhd"}
	mediaExts = []string{".iso"}
)

// openDisk checks, as the pipe client c (user sid), that path is a file
// under root that sid owns, named one of exts, with no link on the way
// (winsec.PinPath), and that nobody can rename or replace until release. real
// is the path to hand to HCS, with the volume named by its GUID.
func openDisk(c net.Conn, sid, root, path string, exts []string) (real string, release func(), err error) {
	return openFile(c, sid, root, path, exts, nil)
}

// openStorageDisk is openDisk for a disk kept outside the glov home, under
// storage: a folder named by its volume's GUID, on NTFS, whose permissions
// and owners the check relies on.
func openStorageDisk(c net.Conn, sid, storage, path string, exts []string) (real string, release func(), err error) {
	if !winsec.IsVolumePath(storage) {
		return "", nil, fmt.Errorf("storage %s: want a path on a volume named by its GUID", storage)
	}
	return openFile(c, sid, storage, path, exts, winsec.Pins.NTFS)
}

func openFile(c net.Conn, sid, root, path string, exts []string, check func(winsec.Pins) error) (real string, release func(), err error) {
	if err := diskPath(root, path, exts); err != nil {
		return "", nil, err
	}
	var pins winsec.Pins
	err = winsec.AsPipeClient(c, func() (err error) {
		if pins, err = winsec.PinPath(path, true); err != nil {
			return err
		}
		var fi windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(pins.Handle(), &fi); err != nil {
			return err
		}
		if fi.NumberOfLinks != 1 {
			return fmt.Errorf("%d hard links", fi.NumberOfLinks)
		}
		owner, err := pins.Owner()
		if err != nil {
			return err
		}
		if owner != sid {
			return fmt.Errorf("owned by %s, not you", owner)
		}
		if check != nil {
			if err := check(pins); err != nil {
				return err
			}
		}
		real, err = pins.VolumePath()
		return err
	})
	if err != nil {
		pins.Close()
		return "", nil, fmt.Errorf("disk %s: %w", path, err)
	}
	return real, pins.Close, nil
}

// diskPath checks path's shape: a clean absolute path under root, with one
// of exts. winsec.PinPath checks the rest of it.
func diskPath(root, path string, exts []string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("disk %s: want a clean absolute path", path)
	}
	if !strings.HasPrefix(strings.ToLower(path), strings.ToLower(strings.TrimSuffix(root, `\`))+`\`) {
		return fmt.Errorf("disk %s: not under %s", path, root)
	}
	if !slices.Contains(exts, strings.ToLower(filepath.Ext(path))) {
		return fmt.Errorf("disk %s: not a %s", path, strings.Join(exts, " or "))
	}
	return nil
}

// Left reports whether the user sid is no longer signed in to session.
func Left(session uint32, sid string) bool {
	if session == 0 { // services, SSH and scheduled tasks: never signed out of, and without a user's token
		return false
	}
	var sessions *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &sessions, &n); err != nil {
		slog.Warn("listing Windows sessions", "err", err)
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(sessions)))
	if !slices.ContainsFunc(unsafe.Slice(sessions, n), func(s windows.WTS_SESSION_INFO) bool { return s.SessionID == session }) {
		return true
	}
	var t windows.Token
	if err := windows.WTSQueryUserToken(session, &t); err != nil {
		return errors.Is(err, windows.ERROR_NO_TOKEN)
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	return err == nil && u.User.Sid.String() != sid
}

// SignedIn reports whether the user sid is signed in to a Windows session
// other than except, connected or not.
func SignedIn(sid string, except uint32) bool {
	var sessions *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &sessions, &n); err != nil {
		slog.Warn("listing Windows sessions", "err", err)
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(sessions)))
	for _, s := range unsafe.Slice(sessions, n) {
		if s.SessionID == except {
			continue
		}
		var t windows.Token
		if windows.WTSQueryUserToken(s.SessionID, &t) != nil {
			continue // no user in it
		}
		u, err := t.GetTokenUser()
		t.Close()
		if err == nil && u.User.Sid.String() == sid {
			return true
		}
	}
	return false
}
