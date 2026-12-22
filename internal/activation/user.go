// User-scope activation: merging the tier ladder's subagent bindings into the
// operator's own Pi settings. The package doc lives in doc.go.

package activation

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	// piDirEnv names the Pi agent directory; honored only when absolute.
	piDirEnv = "PI_CODING_AGENT_DIR"
	// userSettingsName is the Pi settings file inside the agent directory.
	userSettingsName = "settings.json"
	// userDirMode is the mode a missing agent directory component is created with.
	userDirMode = 0o700
	// userNewFileMode is the mode of a newly created settings file.
	userNewFileMode = 0o600
	// userSettingsLimit bounds the settings bytes read.
	userSettingsLimit = 16 << 20
)

// UserOptions overrides how ActivateUser locates the operator's files.
type UserOptions struct {
	// HomeDir overrides the home directory; empty resolves "~". The trusted
	// ~/.lotan layers are read only under the process's own home, so an
	// override that differs from it fails closed when the ladder loads.
	HomeDir string
	// PiDir overrides the Pi agent directory; empty uses $PI_CODING_AGENT_DIR
	// when absolute, else <HomeDir>/.pi/agent.
	PiDir string
}

// UserResult reports what ActivateUser did.
type UserResult struct {
	// Settings is the resolved <PiDir>/settings.json.
	Settings string
	// Changed is true when ActivateUser wrote Settings.
	Changed bool
}

// ActivateUser merges the user-scope tier ladder's subagent bindings into the
// Pi settings file (see RenderUser). The ladder is the user-scope stack: the
// core defaults of the user core root (<home>, else <home>/.lotan/user-assets),
// the trusted ~/.lotan/tiers.toml and the ~/.lotan/overlay personas; no
// repository file is read. A symlinked, non-regular or malformed settings file
// is refused and left untouched, as is any refusal before the write. The file
// is rewritten atomically, with its existing mode (group/other write bits
// dropped) or 0600 when new, and only when the rendered bytes differ.
func ActivateUser(opts UserOptions) (UserResult, error) {
	home, err := resolveUserHome(opts.HomeDir)
	if err != nil {
		return UserResult{}, err
	}
	piDir, err := resolvePiDir(home, opts.PiDir)
	if err != nil {
		return UserResult{}, err
	}
	settingsFile := filepath.Join(piDir, userSettingsName)

	coreRoot, err := userCoreRoot(home)
	if err != nil {
		return UserResult{}, err
	}
	ladder, err := tiers.LoadLayered(tiers.LoadOptions{CoreRoot: coreRoot, GlobalDir: filepath.Join(home, ".lotan")})
	if err != nil {
		return UserResult{}, err
	}
	adapterTOML, err := os.ReadFile(filepath.Join(coreRoot, filepath.FromSlash(tiers.AdapterPath)))
	if err != nil {
		return UserResult{}, fmt.Errorf("activation: read %s: %w", tiers.AdapterPath, err)
	}
	settingsData, mode, err := readUserSettings(settingsFile)
	if err != nil {
		return UserResult{}, err
	}
	rendered, err := RenderUser(Inputs{Ladder: ladder, AdapterTOML: adapterTOML, Settings: settingsData})
	if err != nil {
		return UserResult{}, err
	}
	res := UserResult{Settings: settingsFile}
	if settingsData != nil && bytes.Equal(rendered, settingsData) {
		return res, nil
	}
	if err := writeUserSettings(home, piDir, rendered, mode); err != nil {
		return UserResult{}, err
	}
	res.Changed = true
	return res, nil
}

func resolveUserHome(override string) (string, error) {
	home := override
	if home == "" {
		var ok bool
		if home, ok = fspath.ExpandUser("~"); !ok {
			return "", errors.New("activation: the home directory cannot be resolved")
		}
	}
	resolved, err := fspath.ResolvePrefix(home)
	if err != nil {
		return "", fmt.Errorf("activation: resolve home %s: %w", home, err)
	}
	return resolved, nil
}

func resolvePiDir(home, override string) (string, error) {
	pi := override
	if pi == "" {
		pi = os.Getenv(piDirEnv)
		if pi == "" || !filepath.IsAbs(pi) {
			pi = filepath.Join(home, ".pi", "agent")
		}
	}
	resolved, err := fspath.ResolvePrefix(pi)
	if err != nil {
		return "", fmt.Errorf("activation: resolve %s: %w", pi, err)
	}
	return resolved, nil
}

// userCoreRoot finds the checkout-shaped root holding the user's adapter
// manifest: home when it carries one, else the stealth user-assets root.
func userCoreRoot(home string) (string, error) {
	for _, root := range []string{home, filepath.Join(home, ".lotan", "user-assets")} {
		ok, err := fspath.IsRegularFile(filepath.Join(root, filepath.FromSlash(tiers.AdapterPath)))
		if err != nil {
			return "", fmt.Errorf("activation: %w", err)
		}
		if ok {
			return root, nil
		}
	}
	return "", fmt.Errorf("activation: no user-scope %s under %s or %s; run `lotan init --user` (or `lotan init --stealth`) first",
		tiers.AdapterPath, home, filepath.Join(home, ".lotan", "user-assets"))
}

// readUserSettings reads settings without following a symlink: nil bytes when
// the file is absent, a refusal for a symlink or a non-regular file. mode is
// the existing permission bits, userNewFileMode when absent.
func readUserSettings(path string) (data []byte, mode uint32, err error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return nil, userNewFileMode, nil
	case errors.Is(err, unix.ELOOP):
		return nil, 0, fmt.Errorf("activation: refusing %s: it is a symlink", path)
	case err != nil:
		return nil, 0, fmt.Errorf("activation: read %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("activation: read %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("activation: refusing %s: it is not a regular file", path)
	}
	data, err = io.ReadAll(io.LimitReader(f, userSettingsLimit+1))
	if err != nil {
		return nil, 0, fmt.Errorf("activation: read %s: %w", path, err)
	}
	if len(data) > userSettingsLimit {
		return nil, 0, fmt.Errorf("activation: refusing %s: larger than %d bytes", path, userSettingsLimit)
	}
	if data == nil {
		data = []byte{} // present but empty, not absent
	}
	return data, uint32(info.Mode().Perm()) &^ 0o022, nil
}

// writeUserSettings atomically replaces <piDir>/settings.json, walking piDir
// from "/" without following a link and creating missing components 0700. The
// home directory itself must already exist.
func writeUserSettings(home, piDir string, content []byte, mode uint32) error {
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		return fmt.Errorf("activation: home directory %s does not exist", home)
	}
	fd, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("activation: open /: %w", err)
	}
	for _, el := range strings.Split(strings.TrimPrefix(filepath.Clean(piDir), string(filepath.Separator)), string(filepath.Separator)) {
		if el == "" {
			continue
		}
		next, err := fspath.OpenChildDir(fd, el, fspath.ChildDirOptions{Mode: userDirMode, Access: unix.O_RDONLY})
		_ = unix.Close(fd)
		if err != nil {
			return fmt.Errorf("activation: write %s: %w", piDir, err)
		}
		fd = next
	}
	defer func() { _ = unix.Close(fd) }()
	if err := fspath.WriteFileAt(fd, userSettingsName, content, fspath.WriteOptions{Perm: mode}); err != nil {
		return fmt.Errorf("activation: write %s: %w", filepath.Join(piDir, userSettingsName), err)
	}
	return nil
}
