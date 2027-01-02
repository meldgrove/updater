package main

import (
	"regexp"
	"strconv"
)

// Images are final releases, release candidates or numbered builds of
// main. An old -preview.N is recognised only as an installed version.
type Version struct {
	Major, Minor, Patch int
	Kind                string // "", "rc", "main", "preview"
	Number              int
	Text                string
}

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-(preview|main|rc)\.([1-9][0-9]{0,8}))?$`)

func ParseVersion(text string) (Version, bool) {
	match := versionPattern.FindStringSubmatch(text)
	if match == nil {
		return Version{}, false
	}
	number := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	return Version{Major: number(match[1]), Minor: number(match[2]), Patch: number(match[3]), Kind: match[4], Number: number(match[5]), Text: text}, true
}

func (v Version) IsPrerelease() bool { return v.Kind != "" }

func (v Version) source() string {
	switch v.Kind {
	case "rc":
		return "unstable"
	case "main", "preview":
		return "main"
	default:
		return "stable"
	}
}

// installsAutomatically tells which versions an update mode installs without
// a person, when one is scheduled and again when the host takes the request.
func installsAutomatically(channel string, v Version) bool {
	switch channel {
	case "stable":
		return !v.IsPrerelease()
	case "unstable":
		return !v.IsPrerelease() || v.Kind == "rc"
	case "main":
		return v.Kind == "main"
	}
	return false // manual
}

// Builds of main use the same numbering as their Preview predecessors.
// A release candidate sorts after both, and the final release comes last.
func (v Version) rank() int {
	switch v.Kind {
	case "preview", "main":
		return 0
	case "rc":
		return 1
	default:
		return 2
	}
}

func (v Version) Compare(o Version) int {
	for _, pair := range [][2]int{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}, {v.rank(), o.rank()}, {v.Number, o.Number}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Series is what an image tag that moves without operator action follows:
// "0.2" below 1.0.0, "1" from 1.0.0. A release that needs upgrade steps
// starts a new series.
func (v Version) Series() string {
	if v.Major == 0 {
		return "0." + strconv.Itoa(v.Minor)
	}
	return strconv.Itoa(v.Major)
}

// Newest returns the newest version, or false for an empty list.
func Newest(versions []Version) (Version, bool) {
	var best Version
	found := false
	for _, v := range versions {
		if !found || v.Compare(best) > 0 {
			best, found = v, true
		}
	}
	return best, found
}

// Only explicit release aliases can be followed. A development alias might
// point at a final release today and at an untested build tomorrow.
var stableTagPattern = regexp.MustCompile(`^(?:latest|(?:0|[1-9][0-9]{0,8})(?:\.(?:0|[1-9][0-9]{0,8})){0,2})$`)

func stableTag(tag string) bool { return stableTagPattern.MatchString(tag) }

// reachedBy tells whether an image tag of one to three numbers (0.3, 1,
// 1.2.3) follows a release: 0.3 reaches 0.3.7 but not 0.4.0. Tags that are
// no number (latest) follow everything.
func reachedBy(tag string, v Version) bool {
	parts := regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?$`).FindStringSubmatch(tag)
	if parts == nil {
		return true
	}
	numbers := []int{v.Major, v.Minor, v.Patch}
	for i, part := range parts[1:] {
		if part == "" {
			break
		}
		n, _ := strconv.Atoi(part)
		if n != numbers[i] {
			return false
		}
	}
	return true
}
