package pkgmgr

import (
	"fmt"
	"strconv"
	"strings"
)

// Update policies, set per advisor in config.
const (
	PolicyPin    = "pin"    // never move automatically
	PolicyPatch  = "patch"  // same major.minor
	PolicyMinor  = "minor"  // same major
	PolicyLatest = "latest" // any newer stable release
)

type semver struct {
	major, minor, patch int
	pre                 string
	ok                  bool
}

func parseSemver(v string) semver {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i] // build metadata is ignored
	}
	var s semver
	core := v
	if i := strings.IndexByte(v, '-'); i >= 0 {
		core, s.pre = v[:i], v[i+1:]
	}
	parts := strings.Split(core, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return s
	}
	nums := []*int{&s.major, &s.minor, &s.patch}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return s
		}
		*nums[i] = n
	}
	s.ok = true
	return s
}

// compareVersions orders versions semantically; non-semver strings sort last
// and compare lexically. A prerelease sorts before its release.
func compareVersions(a, b string) int {
	x, y := parseSemver(a), parseSemver(b)
	if !x.ok || !y.ok {
		switch {
		case x.ok:
			return 1
		case y.ok:
			return -1
		}
		return strings.Compare(a, b)
	}
	for _, d := range [][2]int{{x.major, y.major}, {x.minor, y.minor}, {x.patch, y.patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case x.pre == y.pre:
		return 0
	case x.pre == "":
		return 1
	case y.pre == "":
		return -1
	}
	return strings.Compare(x.pre, y.pre)
}

// Newest returns the newest stable version allowed by policy relative to
// current, or "" if none is newer.
func Newest(current string, available []string, policy string) string {
	cur := parseSemver(current)
	best := ""
	for _, v := range available {
		s := parseSemver(v)
		if !s.ok || s.pre != "" || compareVersions(v, current) <= 0 {
			continue
		}
		allowed := false
		switch policy {
		case PolicyLatest:
			allowed = true
		case PolicyMinor:
			allowed = cur.ok && s.major == cur.major
		case PolicyPatch:
			allowed = cur.ok && s.major == cur.major && s.minor == cur.minor
		}
		if allowed && (best == "" || compareVersions(v, best) > 0) {
			best = v
		}
	}
	return best
}

// isMajorBump reports whether moving from a to b crosses a major version.
func isMajorBump(a, b string) bool {
	x, y := parseSemver(a), parseSemver(b)
	return !x.ok || !y.ok || x.major != y.major
}

func validPolicy(p string) error {
	switch p {
	case "", PolicyPin, PolicyPatch, PolicyMinor, PolicyLatest:
		return nil
	}
	return fmt.Errorf("unknown update policy %q (pin, patch, minor, latest)", p)
}
