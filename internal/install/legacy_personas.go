package install

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

const (
	legacyPersonaOwned    = "generated Pi persona at its old path; retire after installing its replacement"
	legacyPersonaBlocked  = "legacy Pi persona path can shadow the replacement; move it aside manually (not a regular, shachar-owned file)"
	legacyPersonaNoTarget = "replacement is not installed; keeping the legacy Pi persona"
)

// IsLegacyPersona reports whether this asset describes the old side of a Pi
// persona relocation, rather than a payload entry to (re)write.
func (a Asset) IsLegacyPersona() bool {
	return a.Detail == legacyPersonaOwned || a.Detail == legacyPersonaBlocked
}

// legacyPersonas judges only the old slots of personas we actually render.
// Other files in .pi/agents, even marked ones without a replacement, are not
// part of this migration. Never traverse a symlink below the scope root.
func legacyPersonas(t Target, entries []archive.Entry) ([]Asset, error) {
	if t.Scope != ScopeRepo {
		return nil, nil
	}
	slots := legacyPersonaSlots(entries)
	if len(slots) == 0 {
		return nil, nil
	}
	dir, res, err := walkNoFollow(t.Root, []string{".pi", "agents"})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.Path(".pi/agents"), err)
	}
	switch res {
	case walkOK:
		defer dir.close()
		return inspectLegacyPersonaSlots(t, dir.fd, slots)
	case walkSymlink:
		return []Asset{{Path: ".pi/agents", State: Modified, Detail: legacyPersonaBlocked}}, nil
	default:
		return nil, nil
	}
}

func legacyPersonaSlots(entries []archive.Entry) []string {
	var slots []string
	for _, e := range entries {
		if old := adapters.LegacyPiPersonaPath(e); old != "" {
			slots = append(slots, old)
		}
	}
	return slots
}

func inspectLegacyPersonaSlots(t Target, fd int, slots []string) ([]Asset, error) {
	var out []Asset
	for _, slot := range slots {
		detail, err := inspectLegacyPersona(fd, path.Base(slot), false)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Path(slot), err)
		}
		if detail != "" {
			out = append(out, Asset{Path: slot, State: Modified, Detail: detail})
		}
	}
	return out, nil
}

// inspectLegacyPersona checks ownership on a no-follow fd. In retirement mode
// it returns an empty detail when the path was already absent or was removed.
func inspectLegacyPersona(dir int, name string, retire bool) (_ string, err error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return "", nil
	case unjudged(err):
		return legacyPersonaBlocked, nil
	case err != nil:
		return "", err
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { err = errors.Join(err, f.Close()) }()
	var pinned unix.Stat_t
	owned, err := legacyPersonaOwnership(f, &pinned)
	switch {
	case err != nil:
		return "", err
	case !owned:
		return legacyPersonaBlocked, nil
	case !retire:
		return legacyPersonaOwned, nil
	default:
		return unlinkLegacyPersona(dir, name, pinned)
	}
}

// legacyPersonaOwnership records the inspected inode and checks its marker
// only when it is a regular file.
func legacyPersonaOwnership(f *os.File, pinned *unix.Stat_t) (bool, error) {
	if err := unix.Fstat(int(f.Fd()), pinned); err != nil {
		return false, err
	}
	if pinned.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, nil
	}
	content, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	return bytes.Contains(content, []byte(adapters.GeneratedMarker)), nil
}

// unlinkLegacyPersona rechecks that the directory entry still names the
// inspected file. Release reconciliation serializes repo writers.
func unlinkLegacyPersona(dir int, name string, pinned unix.Stat_t) (string, error) {
	var current unix.Stat_t
	switch err := unix.Fstatat(dir, name, &current, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return "", nil
	case err != nil:
		return "", err
	}
	if current.Dev != pinned.Dev || current.Ino != pinned.Ino || current.Ctim != pinned.Ctim {
		return legacyPersonaBlocked, nil
	}
	switch err := unix.Unlinkat(dir, name, 0); {
	case errors.Is(err, unix.ENOENT):
		return "", nil
	case err != nil:
		return "", err
	}
	// Make retirement durable before an update can record the new release.
	sync := entrySync.dir
	if sync == nil {
		sync = unix.Fsync
	}
	return "", sync(dir)
}

func retireLegacyPersonas(t Target, before Report, replacements map[string]archive.Entry, rep *ReconcileReport) error {
	for _, a := range before.Assets {
		if a.Detail != legacyPersonaOwned {
			continue
		}
		entry := replacements[".agents/agents/"+path.Base(a.Path)]
		current, err := judgeEntry(t, entry)
		if err != nil {
			return err
		}
		if current.State != Matches {
			rep.Refused = append(rep.Refused, Refusal{Path: a.Path, Reason: legacyPersonaNoTarget})
			continue
		}
		dir, res, err := walkNoFollow(t.Root, []string{".pi", "agents"})
		if err != nil {
			return fmt.Errorf("%s: %w", t.Path(a.Path), err)
		}
		if res == walkOK {
			detail, err := inspectLegacyPersona(dir.fd, path.Base(a.Path), true)
			dir.close()
			if err != nil {
				return fmt.Errorf("%s: %w", t.Path(a.Path), err)
			}
			if detail != "" {
				rep.Refused = append(rep.Refused, Refusal{Path: a.Path, Reason: detail})
				continue
			}
		}
		if res == walkSymlink {
			rep.Refused = append(rep.Refused, Refusal{Path: a.Path, Reason: legacyPersonaBlocked})
			continue
		}
		rep.Retired = append(rep.Retired, a.Path)
	}
	return nil
}
