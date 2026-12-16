package usage

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// MaxAccounts caps DiscoverAccounts' result, base included.
const MaxAccounts = 16

// PoolAccount is the reserved lotan.usage.account value of the pooled
// series; config refuses it as an auth key.
const PoolAccount = "pool"

var accountNumber = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

// Transition-only: DiscoverAccounts and DiscoverProvider serve the scheduler's
// pre-snapshot wiring and are removed when it switches; the snapshot path never
// consults them.
//
// DiscoverAccounts lists the auth keys of the accounts in the auth store: base
// first (even when absent from the store), then base+"-account-"+N for every
// N a positive decimal without leading zeros of at most nine digits, in
// ascending numeric N, at most MaxAccounts in total. Only keys are read; values
// are never inspected. ok is false when the store is unreadable or not a JSON
// object, or is not a regular file of bounded size (see readAuthStore).
func DiscoverAccounts(authFile, base string) ([]string, bool) {
	store, ok := readStoreKeys(authFile)
	if !ok {
		return nil, false
	}
	out, _ := discoverFrom(store, base)
	return out, true
}

// DiscoverProvider is DiscoverAccounts for one provider key plus whether the
// store holds a login for it: present is true iff the store has key itself or
// at least one key+"-account-N" slot that DiscoverAccounts would list.
// accounts is exactly DiscoverAccounts(authFile, key)'s list (base first even
// when absent). ok is false exactly when DiscoverAccounts' ok is false; then
// accounts is nil and present false.
// present is a pure fact about the store: callers (the fleet controller) treat
// the FIRST auth_keys entry as discovered whatever present says, so a missing
// base login keeps today's fail-safe; only a later listed key uses present to
// decide whether it is discovered.
func DiscoverProvider(authFile, key string) (accounts []string, present bool, ok bool) {
	store, ok := readStoreKeys(authFile)
	if !ok {
		return nil, false, false
	}
	accounts, present = discoverFrom(store, key)
	return accounts, present, true
}

// readStoreKeys reads and decodes the auth store once; values stay raw.
func readStoreKeys(authFile string) (map[string]json.RawMessage, bool) {
	raw, err := readAuthStore(authFile)
	if err != nil {
		return nil, false
	}
	var store map[string]json.RawMessage
	if err := json.Unmarshal(raw, &store); err != nil || store == nil {
		return nil, false
	}
	return store, true
}

// discoverFrom lists base and its numbered slots in store and reports whether
// the store holds base or any numbered slot.
func discoverFrom(store map[string]json.RawMessage, base string) ([]string, bool) {
	type numbered struct {
		num int
		key string
	}
	var found []numbered
	prefix := base + "-account-"
	for key := range store {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		n := key[len(prefix):]
		if !accountNumber.MatchString(n) {
			continue
		}
		num, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		found = append(found, numbered{num, key})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].num < found[j].num })
	out := []string{base}
	for _, f := range found {
		out = append(out, f.key)
	}
	if len(out) > MaxAccounts {
		out = out[:MaxAccounts]
	}
	_, hasBase := store[base]
	return out, hasBase || len(found) > 0
}

// maxAuthStoreBytes caps an auth store read. A real store holds a few hundred
// bytes per account, so 64 KiB is far above any genuine file.
const maxAuthStoreBytes = 64 << 10

// errAuthStoreShape is readAuthStore's refusal of a path that is not a
// regular file or is larger than maxAuthStoreBytes. It names neither the
// file's size nor its contents.
var errAuthStoreShape = errors.New("auth store is not a regular file of at most 64 KiB")

// readAuthStore reads the auth store. It opens with O_NONBLOCK so a FIFO at
// path cannot block the open, refuses anything that is not a regular file,
// and reads at most maxAuthStoreBytes: a larger file is refused
// (errAuthStoreShape), never truncated.
func readAuthStore(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errAuthStoreShape
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAuthStoreBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAuthStoreBytes {
		return nil, errAuthStoreShape
	}
	return raw, nil
}
