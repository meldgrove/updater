package main

import (
	"context"
	"errors"
	"regexp"
	"time"
)

// Only a host that can persist a digest in .env can accept a one-time
// install. A protocol 2 host without this capability still handles Stable.
func (e *Engine) manualSources() bool {
	fields, ok := readFields(e.path("watched"))
	return e.cfg.HookURL == "" && e.cfg.VersionVariable != "" && ok &&
		fields["protocol"] == "2" && fields["manual"] == "1"
}

const waitingForStable = "Automatic updates are paused until a signed Stable release in this series includes the installed changes."

// Called with the engine locked.
func (e *Engine) automaticBlocked() *string {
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
	o := &offer{version: &v, Update: Update{Version: v.Text, Source: v.source(), Preview: true, Digest: info.Digest, Revision: info.Revision, PublishedAt: &created}}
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
	installed, all := e.installed, e.versionsSeen
	e.mu.Unlock()
	if installed == nil {
		return nil, nil
	}
	var candidate, head *Version
	for _, v := range all {
		if v.Compare(*installed) <= 0 {
			break
		}
		if v.Kind == "rc" && candidate == nil {
			candidate = &v
		}
		if v.Kind == "main" && head == nil {
			head = &v
		}
	}
	if candidate != nil {
		unstable = e.build(ctx, *candidate, "")
	}
	if head != nil {
		main = e.build(ctx, *head, "")
	}
	if main != nil {
		base := "v" + installed.Text
		if installed.IsPrerelease() {
			base = ""
			if e.cfg.PinnedDigest != "" {
				if before, ok := e.signedImage(ctx, *installed, e.cfg.PinnedDigest); ok {
					base = before.Revision
				}
			}
		}
		if base != "" {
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

// A larger version is insufficient to leave a development build. Require
// the pinned image and the release to have signed revisions, then prove
// ancestry against those immutable commit IDs. Unknown means stay pinned.
func (e *Engine) compatibleRelease(ctx context.Context, installed, release Version) string {
	if !e.manualSources() || e.cfg.PinnedDigest == "" || e.cfg.Tag != installed.Text || release.IsPrerelease() {
		return ""
	}
	before, ok := e.signedImage(ctx, installed, e.cfg.PinnedDigest)
	if !ok {
		return ""
	}
	after, ok := e.signedImage(ctx, release, "")
	if !ok || !e.atCommit(ctx, "v"+release.Text, after.Revision) {
		return ""
	}
	if before.Revision != after.Revision {
		var compare struct {
			Status string `json:"status"`
			Base   struct {
				SHA string `json:"sha"`
			} `json:"merge_base_commit"`
		}
		path := "/repos/" + e.cfg.Repository + "/compare/" + before.Revision + "..." + after.Revision
		if e.github.get(ctx, path, &compare) != nil || compare.Status != "ahead" || compare.Base.SHA != before.Revision {
			return ""
		}
	}
	return after.Digest
}

// Called immediately before writing the request. The host receives the
// checked digest, never a request to follow main or the newest prerelease.
func (e *Engine) installDigest(ctx context.Context, o *offer, manual bool) (string, error) {
	e.mu.Lock()
	installed := e.installed
	e.mu.Unlock()
	if o.version.IsPrerelease() {
		if !manual || !e.manualSources() {
			return "", errors.New("This server cannot pin a one-time build. Run the current host setup.")
		}
		// Reject a changed tag before fetching metadata for any other image.
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		selected := e.build(ctx, *o.version, o.Digest)
		if selected == nil || selected.Source != o.Source || selected.Digest != o.Digest || selected.Revision != o.Revision || !e.manualSources() {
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
	if installed != nil && installed.IsPrerelease() {
		digest := e.compatibleRelease(ctx, *installed, *o.version)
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
