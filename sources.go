package main

import (
	"context"
	"errors"
	"regexp"
	"time"
)

// Only a host that can persist a digest in .env can install development
// builds. Older protocol 2 hosts can still install Stable releases.
func (e *Engine) manualSources() bool {
	fields, ok := readFields(e.path("watched"))
	return e.cfg.HookURL == "" && e.cfg.VersionVariable != "" && ok &&
		fields["protocol"] == "2" && fields["manual"] == "1"
}

const waitingForStable = "Automatic updates are paused until a signed Stable release in this series includes the installed changes."

// Called with the engine locked.
func (e *Engine) automaticBlocked() *string {
	if e.state.Channel == "manual" {
		return nil
	}
	if e.state.Channel == "main" || e.state.Channel == "unstable" {
		if !e.manualSources() {
			return optional("This update mode needs a server that can pin a verified digest. Choose Stable or Manual or refresh the host setup.")
		}
		if e.installed != nil {
			if e.installed.IsPrerelease() && e.cfg.PinnedDigest == "" {
				return optional("Pin the installed build by version and digest to enable automatic updates.")
			}
			if o := e.preferredOffer(); e.checkedChannel == e.state.Channel && o != nil && !e.canSchedule(o) {
				if e.state.Channel == "main" {
					return optional("Automatic updates paused. The main build needs upgrade steps or its compatibility could not be verified. Review the build before installing it manually.")
				}
				return optional("Automatic updates paused until a compatible signed release or release candidate is available in this series.")
			}
			return nil
		}
	}
	if watched, protocol, _ := e.host(); watched && e.cfg.HookURL == "" && (protocol != 2 || e.cfg.VersionVariable == "") {
		return optional("Set VERSION_VARIABLE and run the current host setup to enable updates.")
	}
	switch {
	case e.installed == nil:
		return optional("The installed version is unknown.")
	case e.installed.IsPrerelease():
		if e.cfg.PinnedDigest == "" || !e.manualSources() {
			return optional("Automatic updates are paused. Pin the installed build by version and digest on a server with the current host setup.")
		}
		if e.available == nil || e.available.compatibleDigest == "" || e.checkErr != "" {
			return optional(waitingForStable)
		}
	case !stableTag(e.cfg.Tag):
		return optional("Automatic updates are paused. Change the image tag to a Stable release or series.")
	}
	return nil
}

// The signed metadata for a build must come from the app's repository.
// SOURCE affects release notes only. Neither an unsigned installed image
// nor the operator's Stable-only override relaxes this check.
var revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (e *Engine) signedImage(ctx context.Context, v Version, digest string) (ImageInfo, bool) {
	source := "https://github.com/" + e.cfg.Repository
	e.mu.Lock()
	signed := e.state.Signed
	e.mu.Unlock()
	if signed != "" && signed != source {
		return ImageInfo{}, false
	}
	if repo, ok := ownerRepo(source); !ok || repo != e.cfg.Repository {
		return ImageInfo{}, false
	}
	if digest == "" {
		var err error
		digest, err = e.registry.Digest(ctx, v.Text)
		if err != nil {
			return ImageInfo{}, false
		}
	}
	if !digestPattern.MatchString(digest) {
		return ImageInfo{}, false
	}
	ahead(ctx, func(ctx context.Context) { _, _ = e.info(ctx, digest) })
	if _, err := e.verified(ctx, digest, source); err != nil {
		return ImageInfo{}, false
	}
	info, err := e.info(ctx, digest)
	return info, err == nil && info.Version == v.Text && info.Source == source && revisionPattern.MatchString(info.Revision)
}

// Resolve branch and release refs afresh, including on confirmation. These
// are mutable and must not go through the release notes cache.
func (e *Engine) atCommit(ctx context.Context, ref, revision string) bool {
	var commit struct {
		SHA string `json:"sha"`
	}
	return e.github.get(ctx, "/repos/"+e.cfg.Repository+"/commits/"+ref, &commit) == nil && commit.SHA == revision
}

func (e *Engine) build(ctx context.Context, v Version, expected string) *offer {
	digest, err := e.registry.Digest(ctx, v.Text)
	if err != nil || digest == "" || (expected != "" && digest != expected) {
		return nil
	}
	info, ok := e.signedImage(ctx, v, digest)
	if !ok {
		return nil
	}
	created, err := time.Parse(time.RFC3339, info.Created)
	if err != nil || created.IsZero() {
		return nil
	}
	o := &offer{version: &v, upgradeBase: info.UpgradeBase, Update: Update{Version: v.Text, Source: v.source(), Preview: true, Digest: info.Digest, Revision: info.Revision, PublishedAt: &created}}
	switch v.Kind {
	case "main":
		if !e.atCommit(ctx, "main", info.Revision) {
			return nil
		}
		o.URL = optional(info.Source + "/commit/" + info.Revision)
	case "rc":
		var release struct {
			Tag        string    `json:"tag_name"`
			Published  time.Time `json:"published_at"`
			Prerelease bool      `json:"prerelease"`
			Draft      bool      `json:"draft"`
			Body       string    `json:"body"`
		}
		tag := "v" + v.Text
		if e.github.get(ctx, "/repos/"+e.cfg.Repository+"/releases/tags/"+tag, &release) != nil ||
			release.Draft || !release.Prerelease || release.Tag != tag || release.Published.IsZero() ||
			!e.atCommit(ctx, tag, info.Revision) {
			return nil
		}
		o.PublishedAt = &release.Published
		o.URL = optional(info.Source + "/releases/tag/" + tag)
		o.Notes, o.Changes = limitNotes(releaseNotes(release.Body))
	default:
		return nil
	}
	return o
}

// Check the newest of each kind only. Never fall back to an older main
// commit while the current build is missing, unsigned or still running.
func (e *Engine) findBuilds(ctx context.Context) (main, unstable *offer) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e.mu.Lock()
	installed, all, channel := e.installed, e.versionsSeen, e.state.Channel
	e.mu.Unlock()
	if installed == nil {
		return nil, nil
	}
	var candidate, head *Version
	for _, v := range all {
		if v.Compare(*installed) <= 0 {
			break
		}
		// An out-of-series candidate must not hide an eligible one.
		if v.Kind == "rc" && (candidate == nil ||
			channel == "unstable" && candidate.Series() != installed.Series() && v.Series() == installed.Series()) {
			candidate = &v
		}
		if v.Kind == "main" && head == nil {
			head = &v
		}
	}
	if head != nil {
		ahead(ctx, func(ctx context.Context) { e.build(ctx, *head, "") })
	}
	if (channel == "main" && head != nil || channel == "unstable" && candidate != nil) && (!installed.IsPrerelease() || e.cfg.PinnedDigest != "") {
		ahead(ctx, func(ctx context.Context) { e.signedImage(ctx, *installed, e.cfg.PinnedDigest) })
	}
	if candidate != nil {
		unstable = e.build(ctx, *candidate, "")
	}
	if head != nil {
		main = e.build(ctx, *head, "")
	}
	if main != nil {
		ahead(ctx, func(ctx context.Context) {
			if base := e.compareBase(ctx, *installed); base != "" {
				_, _ = e.github.Changes(ctx, e.cfg.Repository, base, main.Revision)
			}
		})
	}
	// Before the notes, which are optional and may take the rest of the time.
	for _, o := range []*offer{main, unstable} {
		if o != nil && o.Source == channel && o.version.Series() == installed.Series() {
			o.compatibleDigest = e.compatibleDigest(ctx, *installed, o)
		}
	}
	if main != nil {
		if base := e.compareBase(ctx, *installed); base != "" {
			main.URL = optional("https://github.com/" + e.cfg.Repository + "/compare/" + base + "..." + main.Revision)
			if changes, err := e.github.Changes(ctx, e.cfg.Repository, base, main.Revision); err == nil {
				main.Notes, main.Changes = limitNotes(changes)
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, o := range []*offer{main, unstable} {
		if o != nil {
			o.Failed = optional(e.state.Failed[o.Version])
		}
	}
	return main, unstable
}

// compareBase is what the changes of a main build are counted from: the tag
// or signed commit of the installed version; empty when it is not known.
func (e *Engine) compareBase(ctx context.Context, installed Version) string {
	if !installed.IsPrerelease() {
		return "v" + installed.Text
	}
	if e.cfg.PinnedDigest != "" {
		if before, ok := e.signedImage(ctx, installed, e.cfg.PinnedDigest); ok {
			return before.Revision
		}
	}
	return ""
}

// The two revisions must match or GitHub must confirm the earlier
// commit is an ancestor. Never compare mutable tag names here.
func (e *Engine) includes(ctx context.Context, revision, earlier string) bool {
	if !revisionPattern.MatchString(earlier) || !revisionPattern.MatchString(revision) {
		return false
	}
	if revision == earlier {
		return true
	}
	var compare struct {
		Status string `json:"status"`
		Base   struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	path := "/repos/" + e.cfg.Repository + "/compare/" + earlier + "..." + revision
	return e.github.get(ctx, path, &compare) == nil && compare.Status == "ahead" && compare.Base.SHA == earlier
}

// A larger version alone does not establish compatibility with a
// development build. Require signed images and proven ancestry. A main
// build must also prove no new operator steps are required.
func (e *Engine) compatibleDigest(ctx context.Context, installed Version, target *offer) string {
	if !e.manualSources() || (installed.IsPrerelease() && (e.cfg.PinnedDigest == "" || e.cfg.Tag != installed.Text)) {
		return ""
	}
	before, ok := e.signedImage(ctx, installed, e.cfg.PinnedDigest)
	if !ok || (!installed.IsPrerelease() && !e.atCommit(ctx, "v"+installed.Text, before.Revision)) {
		return ""
	}
	digest, revision := target.Digest, target.Revision
	if !target.version.IsPrerelease() {
		after, ok := e.signedImage(ctx, *target.version, "")
		if !ok || !e.atCommit(ctx, "v"+target.Version, after.Revision) {
			return ""
		}
		digest, revision = after.Digest, after.Revision
	}
	if target.version.Kind == "main" && target.upgradeBase != "none" && !e.includes(ctx, before.Revision, target.upgradeBase) {
		return ""
	}
	if !e.includes(ctx, revision, before.Revision) {
		return ""
	}
	return digest
}

// Called immediately before writing the request. The host receives the
// checked digest, never a request to follow main or the newest prerelease.
func (e *Engine) installDigest(ctx context.Context, o *offer, manual bool) (string, error) {
	e.mu.Lock()
	installed := e.installed
	e.mu.Unlock()
	if o.version.IsPrerelease() {
		if !e.manualSources() {
			return "", errors.New("This server cannot pin a development build. Run the current host setup.")
		}
		// Reject a changed tag before fetching metadata for any other image.
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		selected := e.build(ctx, *o.version, o.Digest)
		if selected == nil || selected.Source != o.Source || selected.Digest != o.Digest || selected.Revision != o.Revision ||
			(!manual && (installed == nil || e.compatibleDigest(ctx, *installed, selected) != o.Digest)) || !e.manualSources() {
			e.mu.Lock()
			if o == e.main {
				e.main = nil
			}
			if o == e.unstable {
				e.unstable = nil
			}
			e.mu.Unlock()
			return "", errors.New("The selected build changed or cannot be verified. Check for updates again.")
		}
		return selected.Digest, nil
	}
	if installed != nil && (installed.IsPrerelease() || !manual && e.state.Channel == "unstable") {
		digest := e.compatibleDigest(ctx, *installed, o)
		if digest == "" || (!manual && digest != o.compatibleDigest) {
			e.mu.Lock()
			if e.available == o {
				o.compatibleDigest = ""
				o.InstallsAt = nil
			}
			e.mu.Unlock()
			return "", errors.New(waitingForStable)
		}
		return digest, nil
	}
	return e.checkSignature(ctx, o)
}
