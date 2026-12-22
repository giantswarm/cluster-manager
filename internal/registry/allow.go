package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultRegistry is the registry the allow list names when none is
// configured: the one Giant Swarm's catalog charts are published to.
const DefaultRegistry = "gsoci.azurecr.io"

// AllowList is the set of registry hosts the app chart tools read and deploy
// from, matched exactly (host and port, case ignored): a host that merely
// ends or starts like an allowed one is not allowed.
type AllowList struct {
	hosts []string
}

// NewAllowList builds an allow list from hosts as configured; empty entries
// are ignored, a host with a scheme, path or user part is refused.
func NewAllowList(hosts []string) (AllowList, error) {
	var out []string
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if strings.ContainsAny(h, "/@?#") || strings.Contains(h, "://") {
			return AllowList{}, fmt.Errorf("registry %q: want a host, with an optional port (gsoci.azurecr.io)", h)
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return AllowList{hosts: out}, nil
}

// Hosts are the allowed hosts, in their configured order.
func (a AllowList) Hosts() []string { return slices.Clone(a.hosts) }

// Allows says whether the registry of ref is on the list.
func (a AllowList) Allows(ref Ref) bool {
	return slices.Contains(a.hosts, strings.ToLower(ref.Host))
}

// Check is Allows as an error naming the hosts that are allowed.
func (a AllowList) Check(ref Ref) error {
	if a.Allows(ref) {
		return nil
	}
	if len(a.hosts) == 0 {
		return fmt.Errorf("registry %s is not allowed: this server allows no registry for app charts", ref.Host)
	}
	return fmt.Errorf("registry %s is not allowed: this server reads and deploys app charts from %s only", ref.Host, strings.Join(a.hosts, ", "))
}

// DirCredentials reads read credentials from a directory with one
// subdirectory per registry host, holding the files `username` and
// `password` (a Secret mounted per host). The files are read on every
// lookup, so a rotated Secret takes effect without a restart. A host without
// a subdirectory is read anonymously.
func DirCredentials(dir string) Credentials {
	return func(host string) (Credential, bool, error) {
		host = strings.ToLower(host)
		if dir == "" || host == "" || host != filepath.Base(host) || host == "." || host == ".." {
			return Credential{}, false, nil
		}
		base := filepath.Join(dir, host)
		user, err := os.ReadFile(filepath.Join(base, "username")) // #nosec G304 -- operator-provided directory; host checked to be one path element
		if errors.Is(err, fs.ErrNotExist) {
			return Credential{}, false, nil
		}
		if err != nil {
			return Credential{}, false, err
		}
		pass, err := os.ReadFile(filepath.Join(base, "password")) // #nosec G304 -- operator-provided directory; host checked to be one path element
		if err != nil {
			return Credential{}, false, fmt.Errorf("%s has a username and no readable password: %w", host, err)
		}
		return Credential{Username: strings.TrimSpace(string(user)), Password: strings.TrimRight(string(pass), "\r\n")}, true, nil
	}
}
