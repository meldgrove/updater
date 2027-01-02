package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Engine decides what to install and when. One goroutine (Run) does all
// checks and installations; the API hands its requests to it.
type Engine struct {
	cfg      Config
	registry *Registry
	github   *GitHub
	now      func() time.Time
	hostname string
	logf     func(format string, args ...any)
	hook     *http.Client

	requests chan func(context.Context)

	mu             sync.Mutex
	state          State
	installed      *Version // pinned: the version that runs
	available      *offer
	attention      *offer
	main, unstable *offer
	checking       bool
	checkedAt      time.Time
	checkedChannel string // mode for which the current offers were evaluated
	checkErr       string
	versionsSeen   []Version // the registry's versions at the last check, newest first
	wakeAt         time.Time // a ready update waits for the window to open
	infos          map[string]ImageInfo
	expected       []question // what the last check asked, when it succeeded
	logged         map[string]time.Time
	lastMode       string

	signatures *Signatures
	signature  string                 // required, not-signed, or "" while not known (Status)
	verdicts   map[string]attestation // digest and repository: a verified signature
}

// offer is an update the app can show.
type offer struct {
	Update
	version          *Version
	compatibleDigest string     // checked digest containing the installed changes
	upgradeBase      string     // signed operator-action marker on a development build
	digest           string     // following a tag: the image it points to
	released         *time.Time // the GitHub release date, which the cooldown counts from
}

// Update is an update as the API shows it (docs/updates.md, "HTTP API").
type Update struct {
	Version     string     `json:"version"`
	Source      string     `json:"source,omitempty"`
	Digest      string     `json:"digest,omitempty"`
	Revision    string     `json:"revision,omitempty"`
	Preview     bool       `json:"preview"`
	PublishedAt *time.Time `json:"publishedAt"`
	URL         *string    `json:"url"`
	Notes       []string   `json:"notes"`
	Changes     int        `json:"changes"`
	InstallsAt  *time.Time `json:"installsAt"`
	Failed      *string    `json:"failed"`
}

func NewEngine(cfg Config, logf func(string, ...any)) *Engine {
	hostname, _ := os.Hostname()
	return &Engine{
		cfg:      cfg,
		registry: NewRegistry(cfg),
		github:   NewGitHub(cfg),
		now:      time.Now,
		hostname: hostname,
		logf:     logf,
		// The deploy link is called as given: no redirects, which could carry
		// the token elsewhere.
		hook: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		requests:   make(chan func(context.Context)),
		infos:      map[string]ImageInfo{},
		logged:     map[string]time.Time{},
		signatures: NewSignatures(cfg.Trigger, cfg.Version),
		verdicts:   map[string]attestation{},
	}
}

func (e *Engine) path(name string) string { return filepath.Join(e.cfg.Trigger, name) }

// deployment is what can install an update here. It follows from the settings
// and from the file the host setup leaves in the volume, which can change at
// any time.
type deployment struct {
	mode    string // host, platform or off (docs: "Modes")
	watched bool   // a host setup watches the volume, also one that cannot install
	project string // the Docker Compose project it serves
	// pinned: a server installs an exact version, which its host writes to
	// .env, now or once its host setup runs. Otherwise the tag decides.
	pinned bool
	// digests: the host can also keep a digest in .env, as development builds
	// need. Older hosts of protocol 2 install only Stable releases.
	digests bool
}

func (e *Engine) deployment() deployment {
	fields, watched := readFields(e.path("watched"))
	current := fields["protocol"] == "2"
	d := deployment{mode: "off", watched: watched, project: fields["project"]}
	switch {
	case e.cfg.HookURL != "":
		d.mode = "platform"
	case e.cfg.VersionVariable != "":
		d.pinned = !watched || current
		if current {
			d.mode = "host"
			d.digests = fields["manual"] == "1"
		}
	}
	return d
}

func (e *Engine) mode() string { return e.deployment().mode }

func (e *Engine) pinned() bool { return e.deployment().pinned }

func (e *Engine) manualSources() bool { return e.deployment().digests }

func (e *Engine) save() error {
	err := e.state.save(e.path("state.json"))
	if err != nil {
		e.once("save", 24*time.Hour, "Cannot keep the state in %s: %v", e.cfg.Trigger, err)
	}
	return err
}

// once logs a message at most once per period for its key.
func (e *Engine) once(key string, period time.Duration, format string, args ...any) {
	if at, ok := e.logged[key]; ok && e.now().Sub(at) < period {
		return
	}
	e.logged[key] = e.now()
	e.logf(format, args...)
}

func (e *Engine) projectHint() string {
	return "meldgrove-updater-" + orDefault(e.deployment().project, "<project>")
}

// start reads the state and what is installed. Called once by Run.
func (e *Engine) start() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = loadState(e.path("state.json"))
	if e.state.Image != "" && imageName(e.state.Image) != e.cfg.ImageName() {
		// Another image (a renamed app): what the updater knew is about that one.
		e.state = State{Format: stateFormat, Channel: e.state.Channel, Seen: map[string]int64{}, Failed: map[string]string{}}
	}
	fresh := e.state.Container != e.hostname || e.state.Image != e.cfg.Image
	e.state.Container, e.state.Image = e.hostname, e.cfg.Image
	e.lastMode = e.mode()
	// Do not replay an old Preview request (including a release that
	// skipped the cooldown). A missing request is already in progress:
	// keep following its result instead of starting another installation.
	if i := e.state.Install; i != nil {
		dropped := !e.state.pendingAllowed() && os.Remove(e.path("deploy")) == nil
		if dropped || e.cancelled(i) {
			e.rejected(i, "Cancelled an invalid or outdated update request. Check for updates again.")
		}
	}
	switch e.state.Channel {
	case "manual", "unstable", "main":
	default:
		e.state.Channel = "stable" // includes missing settings and retired Preview
	}
	if v, ok := ParseVersion(e.cfg.Tag); ok {
		e.installed = &v
		e.state.Installed = v.Text
	} else if fresh {
		// A deployment has just pulled what the tag points to now.
		e.state.Installed, e.state.InstalledDigest = "", ""
	} else if v, ok := ParseVersion(e.state.Installed); ok {
		e.installed = &v
	}
	if !fresh && e.state.InstalledDigest != "" {
		e.logf("Current image: %s, as before the restart.", e.state.InstalledDigest)
	}
	if e.state.Install != nil && e.state.Install.Legacy && fresh {
		// An older host setup recreated this container: it installed.
		e.finish(Last{Version: e.state.Install.Version, Result: "accepted", FinishedAt: e.now()})
	}
	if e.save() == nil {
		_ = os.Remove(e.path("cancelled"))
	}
}

func imageName(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i]
	}
	return image
}

// Run checks once at start and then every interval, and serves requests.
func (e *Engine) Run(ctx context.Context) {
	e.start()
	poll := time.NewTicker(500 * time.Millisecond) // reads files only during an installation
	defer poll.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	next := e.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			e.check(ctx)
			e.autoInstall(ctx)
			wait := e.nextCheck()
			next = e.now().Add(wait)
			timer.Reset(wait)
		case <-poll.C:
			e.pollHost()
		case request := <-e.requests:
			request(ctx)
			// A check may bring an update due sooner; never later than planned.
			if wait := e.nextCheck(); e.now().Add(wait).Before(next) {
				next = e.now().Add(wait)
				timer.Reset(wait)
			}
		}
	}
}

// nextCheck is the interval, or less when an update becomes due sooner or the
// last check failed.
func (e *Engine) nextCheck() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	wait := e.cfg.Interval
	if e.checkErr != "" && wait > time.Minute {
		wait = time.Minute
	}
	if o := e.preferredOffer(); o != nil && o.InstallsAt != nil && e.mode() != "off" {
		if until := o.InstallsAt.Sub(e.now()); until > 0 && until < wait {
			wait = until + time.Second
		}
	}
	// While off, nothing clears a wake-up that has passed.
	if !e.wakeAt.IsZero() && e.mode() != "off" {
		if until := e.wakeAt.Sub(e.now()); until < wait {
			wait = until + time.Second
		}
	}
	if wait < time.Second {
		wait = time.Second
	}
	return wait
}

// do hands a request to the Run goroutine and waits for its result, at
// most timeout. accepted is false when Run did not take the request in time
// (nothing happened); done is false when it still runs.
func do[T any](e *Engine, ctx context.Context, timeout time.Duration, request func(context.Context) T) (result T, accepted, done bool) {
	results := make(chan T, 1) // buffered: a late result never blocks Run
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case e.requests <- func(ctx context.Context) { results <- request(ctx) }:
	case <-wait.Done():
		return result, false, false
	}
	select {
	case result = <-results:
		return result, true, true
	case <-wait.Done():
		return result, true, false
	}
}

// check reads the registry and decides what is available.
func (e *Engine) check(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	e.mu.Lock()
	e.checking = true
	if mode := e.mode(); mode != e.lastMode {
		switch mode {
		case "off":
			e.logf("Automatic updates are off: no host watches %s any more.", e.cfg.Trigger)
		case "host":
			e.logf("The host deploys: it watches %s.", e.cfg.Trigger)
		}
		e.lastMode = mode
	}
	expected := e.expected
	e.mu.Unlock()
	ctx, round := newRound(ctx)
	round.expect(expected)
	var err error
	if e.pinned() {
		err = e.checkPinned(ctx)
	} else {
		err = e.checkTag(ctx)
	}
	if err == nil {
		err = e.updateSignature(ctx)
	}
	var main, unstable *offer
	if err == nil && e.manualSources() {
		main, unstable = e.findBuilds(ctx)
	}
	asked := round.end(err != nil)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checking = false
	// After a failure, the next check asks step by step: it comes within a
	// minute, and GitHub allows few requests.
	e.expected = nil
	if err == nil {
		e.expected = asked
	}
	e.main, e.unstable = main, unstable
	if e.available != nil {
		e.available.InstallsAt = nil
		e.available.Failed = optional(e.state.Failed[e.available.Version])
	}
	if err != nil {
		if e.checkErr != err.Error() {
			e.logf("%s", err.Error())
		}
		e.checkErr = err.Error()
		return
	}
	e.checkErr = ""
	if o := e.preferredOffer(); o != nil && o.Failed == nil && e.mode() != "off" && e.canSchedule(o) {
		_, at := e.schedule(o, e.now())
		at = at.UTC()
		o.InstallsAt = &at
	}
	e.checkedAt = e.now()
	e.checkedChannel = e.state.Channel
	e.save()
}

// info reads an image's annotations once per version or digest; they never
// change for those.
func (e *Engine) info(ctx context.Context, reference string) (ImageInfo, error) {
	e.mu.Lock()
	info, ok := e.infos[reference]
	e.mu.Unlock()
	if ok {
		return info, nil
	}
	info, err := e.registry.Info(ctx, reference)
	if err != nil {
		return info, err
	}
	e.mu.Lock()
	e.infos[reference] = info
	e.mu.Unlock()
	return info, nil
}

func (e *Engine) versions(ctx context.Context) ([]Version, error) {
	tags, err := e.registry.Tags(ctx)
	if err != nil {
		return nil, err
	}
	var versions []Version
	for _, tag := range tags {
		if v, ok := ParseVersion(tag); ok {
			versions = append(versions, v)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].Compare(versions[j]) > 0 })
	return versions, nil
}

// checkPinned offers only Stable releases to existing clients.
func (e *Engine) checkPinned(ctx context.Context) error {
	e.mu.Lock()
	installed := e.installed
	failed := e.checkErr != ""
	e.mu.Unlock()
	e.signaturesAhead(ctx, nil)
	if installed == nil {
		info, err := e.info(ctx, e.cfg.Tag)
		if err != nil {
			return fmt.Errorf("Cannot tell which version runs: %v", err)
		}
		e.mu.Lock()
		delete(e.infos, e.cfg.Tag) // the tag moves
		e.mu.Unlock()
		v, ok := ParseVersion(info.Version)
		if !ok {
			return fmt.Errorf("Cannot tell which version runs: the image %s names no version. Set %s to a version, such as 0.2.0.", e.cfg.Image, e.cfg.VersionVariable)
		}
		installed = &v
		e.mu.Lock()
		e.installed, e.state.Installed = installed, v.Text
		e.mu.Unlock()
		e.logf("Installed version: %s.", v.Text)
	}
	all, err := e.versions(ctx)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.versionsSeen = all
	now := e.now()
	// Forget versions at or below the installed one, but not while an
	// installation runs: the container of the version being tried may
	// still go back to the one before, and older failures must stay.
	if e.state.Install == nil {
		for key := range e.state.Seen {
			if v, ok := ParseVersion(key); !ok || v.Compare(*installed) <= 0 {
				delete(e.state.Seen, key)
			}
		}
		for key := range e.state.Failed {
			if v, ok := ParseVersion(key); !ok || v.Compare(*installed) <= 0 {
				delete(e.state.Failed, key)
			}
		}
	}
	var inSeries, newer []Version
	for _, v := range all {
		if v.Compare(*installed) <= 0 || v.IsPrerelease() {
			continue
		}
		if _, ok := e.state.Seen[v.Text]; !ok {
			e.state.Seen[v.Text] = now.Unix()
		}
		if v.Series() == installed.Series() {
			inSeries = append(inSeries, v)
		} else {
			newer = append(newer, v)
		}
	}
	e.mu.Unlock()

	// While the releases are described: the builds, and the signature of the
	// release that may install next.
	if e.manualSources() && !failed {
		ahead(ctx, func(ctx context.Context) { e.findBuilds(ctx) })
	}
	if v, ok := Newest(newer); ok {
		ahead(ctx, func(ctx context.Context) { e.describe(ctx, v, *installed, all) })
	}
	var available, attention *offer
	if v, ok := Newest(inSeries); ok {
		e.signaturesAhead(ctx, func(ctx context.Context) string {
			info, _ := e.info(ctx, v.Text)
			return info.Digest
		})
		available = e.describe(ctx, v, *installed, all)
		if installed.IsPrerelease() || e.state.Channel == "unstable" {
			available.compatibleDigest = e.compatibleDigest(ctx, *installed, available)
		}
	}
	if v, ok := Newest(newer); ok {
		attention = e.describe(ctx, v, *installed, all)
	}
	e.mu.Lock()
	if attention != nil {
		if message, failed := e.state.Failed[attention.Version]; failed {
			attention.Failed = &message
		}
	}
	e.available, e.attention = available, attention
	e.mu.Unlock()
	return nil
}

// describe finds the notes, link and date of a version.
func (e *Engine) describe(ctx context.Context, v Version, installed Version, all []Version) *offer {
	o := &offer{version: &v, Update: Update{Version: v.Text, Preview: v.IsPrerelease(), Notes: []string{}}}
	info, _ := e.info(ctx, v.Text)
	// Nobody has checked the image under this tag yet, and it could name any
	// repository as its source. Admins follow the link and its upgrade steps,
	// so it leads to the repository that must sign the updates. The image
	// counts only for an app that is not signed.
	source, err := e.signedBy(ctx)
	if err == nil {
		source = orDefault(source, info.Source)
	}
	repo, hasRepo := ownerRepo(orDefault(e.cfg.Source, source))
	if created, err := time.Parse(time.RFC3339, info.Created); err == nil {
		o.PublishedAt = &created
	}

	if !hasRepo {
		return o
	}
	link := fmt.Sprintf("https://github.com/%s/releases/tag/v%s", repo, v.Text)
	o.URL = &link
	var releases []Version
	for _, r := range all {
		if !r.IsPrerelease() && r.Compare(v) <= 0 && r.Compare(installed) > 0 && len(releases) < 5 {
			releases = append(releases, r)
			ahead(ctx, func(ctx context.Context) { _, _ = e.github.Release(ctx, repo, r.Text) })
		}
	}
	if release, err := e.github.Release(ctx, repo, v.Text); err == nil {
		if release.URL != "" {
			o.URL = &release.URL
		}
		if !release.PublishedAt.IsZero() {
			published := release.PublishedAt
			o.PublishedAt, o.released = &published, &published
		}
	}
	// The notes of every release since the installed one, newest first.
	var notes []string
	for _, r := range releases {
		if release, err := e.github.Release(ctx, repo, r.Text); err == nil {
			notes = append(notes, release.Notes...)
		}
	}
	o.Notes, o.Changes = limitNotes(notes)
	return o
}

func limitNotes(notes []string) ([]string, int) {
	seen := map[string]bool{}
	unique := []string{}
	for _, note := range notes {
		if !seen[note] {
			seen[note] = true
			unique = append(unique, note)
		}
	}
	if len(unique) > 15 {
		return unique[:15], len(unique)
	}
	return unique, len(unique)
}

// schedule tells when an offer may install on its own: once its cooldown is
// over and the window is open, now at the earliest. The app shows this time,
// and the installation follows it.
//
// The cooldown starts at the release date or the first registry check
// that saw the release. A moving tag always uses the first sighting.
// Called with the engine locked.
func (e *Engine) schedule(o *offer, now time.Time) (cooled, installs time.Time) {
	cooled = now
	if e.state.Channel == "stable" {
		if at := e.cooledAt(o); at.After(now) {
			cooled = at
		}
	}
	return cooled, e.cfg.Window.NextOpen(cooled.In(e.cfg.Location))
}

func (e *Engine) cooledAt(o *offer) time.Time {
	key := o.Version
	if o.digest != "" {
		key = o.digest
	}
	seen := time.Unix(e.state.Seen[key], 0)
	if e.state.Seen[key] == 0 {
		seen = e.now() // not seen by a check yet: later than the caller's now
	}
	out := seen
	if o.released != nil && e.pinned() {
		out = *o.released
	}
	return out.Add(e.cfg.Cooldown)
}

// checkTag follows the image tag, as on a platform.
func (e *Engine) checkTag(ctx context.Context) error {
	e.mu.Lock()
	installedDigest := e.state.InstalledDigest
	e.mu.Unlock()
	ahead(ctx, func(ctx context.Context) { _, _ = e.versions(ctx) })
	latest, err := e.registry.Digest(ctx, e.cfg.Tag)
	if err != nil {
		return err
	}
	if installedDigest == "" {
		installedDigest = latest
		e.mu.Lock()
		e.state.InstalledDigest = latest
		e.mu.Unlock()
		e.logf("Current image: %s", latest)
	}
	if latest != installedDigest {
		e.signaturesAhead(ctx, func(context.Context) string { return latest })
	} else {
		e.signaturesAhead(ctx, nil)
	}
	var installed *Version
	if info, err := e.info(ctx, installedDigest); err == nil {
		if v, ok := ParseVersion(info.Version); ok {
			installed = &v
		}
	}
	e.mu.Lock()
	if installed != nil {
		e.installed, e.state.Installed = installed, installed.Text
	}
	var available *offer
	if latest != installedDigest {
		if _, ok := e.state.Seen[latest]; !ok {
			// A newer image starts the cooldown again.
			e.state.Seen = map[string]int64{latest: e.now().Unix()}
			e.logf("%s points to a new image: %s.", e.cfg.Image, latest)
		}
	} else {
		e.state.Seen = map[string]int64{}
	}
	e.mu.Unlock()

	var all []Version
	if versions, err := e.versions(ctx); err == nil {
		all = versions
	}
	if latest != installedDigest && installed != nil && stableTag(e.cfg.Tag) {
		info, err := e.info(ctx, latest)
		if err != nil {
			return err
		}
		if v, ok := ParseVersion(info.Version); ok && !v.IsPrerelease() && v.Series() == installed.Series() && reachedBy(e.cfg.Tag, v) {
			available = e.describe(ctx, v, *installed, all)
			available.digest = latest
		}
	}

	// A release that the tag never reaches needs someone to change the tag.
	var attention *offer
	for _, r := range all {
		if r.IsPrerelease() {
			continue
		}
		if (installed == nil || r.Compare(*installed) > 0) && (beyondTag(e.cfg.Tag, r) || (installed != nil && r.Series() != installed.Series())) {
			if installed != nil {
				attention = e.describe(ctx, r, *installed, all)
			} else {
				attention = &offer{version: &r, Update: Update{Version: r.Text, Notes: []string{}}}
			}
			e.mu.Lock()
			e.once("newer "+r.Text, 24*time.Hour, "Release %s is out, and the tag %s does not reach it. To install it, read the release notes of every release since yours, then change the tag.", r.Text, e.cfg.Tag)
			e.mu.Unlock()
		}
		break // the newest release only
	}
	e.mu.Lock()
	e.available, e.attention = available, attention
	e.mu.Unlock()
	return nil
}

// beyondTag: a release greater than the tag in the parts the tag names (0.4.0
// for the tag 0.3, not 0.2.9).
func beyondTag(tag string, v Version) bool {
	parts := strings.Count(tag, ".") + 1
	if parts > 3 {
		return false
	}
	t, ok := ParseVersion(tag + strings.Repeat(".0", 3-parts))
	if !ok || t.IsPrerelease() {
		return false
	}
	a := []int{v.Major, v.Minor, v.Patch}[:parts]
	b := []int{t.Major, t.Minor, t.Patch}[:parts]
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// Only one offer is scheduled. A release always supersedes its own
// candidate. The other offers remain available for an explicit install.
// Called with the engine locked.
func (e *Engine) preferredOffer() *offer {
	switch e.state.Channel {
	case "stable":
		return e.available
	case "main":
		return e.main
	case "unstable":
		if e.available == nil {
			return e.unstable
		}
		if rc := e.unstable; rc != nil && rc.Failed == nil && rc.version.Compare(*e.available.version) > 0 && e.canSchedule(rc) {
			return rc
		}
		return e.available
	}
	return nil
}

// Called with the engine locked. Recheck host capabilities even when
// the mode was saved before the host or deployment settings changed.
func (e *Engine) canSchedule(o *offer) bool {
	installed := e.installed
	if installed == nil || o.version == nil || o.version.Series() != installed.Series() {
		return false
	}
	if !installed.IsPrerelease() && !stableTag(e.cfg.Tag) {
		return false
	}
	if !installsAutomatically(e.state.Channel, *o.version) {
		return false
	}
	if e.state.Channel == "stable" && !installed.IsPrerelease() {
		return true
	}
	return e.manualSources() && o.compatibleDigest != ""
}

// autoInstall installs what is due (docs: "Automatic install").
func (e *Engine) autoInstall(ctx context.Context) {
	if e.mode() == "off" {
		return
	}
	e.mu.Lock()
	busy := e.state.Install != nil
	available := e.preferredOffer()
	stale := e.checkErr != "" || e.checkedChannel != e.state.Channel || available == nil || !e.canSchedule(available)
	stable := e.state.Channel == "stable"
	e.wakeAt = time.Time{}
	e.mu.Unlock()
	// Only from a check that just succeeded: an older offer may be gone.
	if busy || stale {
		return
	}
	var due *offer
	if stable && e.pinned() && available.compatibleDigest == "" {
		due = e.dueVersion(ctx)
	} else if available.InstallsAt != nil && !available.InstallsAt.After(e.now()) {
		due = available
	} else if available.InstallsAt != nil && e.cfg.Window != nil && !e.cfg.Window.Contains(e.now().In(e.cfg.Location)) {
		e.mu.Lock()
		e.once("window "+available.Version, 24*time.Hour, "Waiting for the window that opens at %s.", e.cfg.Window.Text[:5])
		e.wakeAt = e.cfg.Window.NextOpen(e.now().In(e.cfg.Location))
		e.mu.Unlock()
	}
	if due == nil {
		return
	}
	var shown reported
	if err := e.install(ctx, due, false); err != nil && !errors.As(err, &shown) {
		e.logf("%s", err.Error())
	}
}

// dueVersion is the newest candidate that may install now: on Stable the
// newest release of the series that is out for the cooldown.
func (e *Engine) dueVersion(ctx context.Context) *offer {
	e.mu.Lock()
	installed := e.installed
	all := e.versionsSeen
	e.mu.Unlock()
	if installed == nil || installed.IsPrerelease() {
		return nil
	}
	now := e.now()
	for _, v := range all { // newest first
		if v.Compare(*installed) <= 0 {
			break
		}
		if v.IsPrerelease() || v.Series() != installed.Series() {
			continue
		}
		e.mu.Lock()
		_, failed := e.state.Failed[v.Text]
		e.mu.Unlock()
		if failed {
			continue
		}
		o := &offer{version: &v, Update: Update{Version: v.Text, Preview: v.IsPrerelease(), Notes: []string{}}}
		e.mu.Lock()
		if e.available != nil && e.available.Version == v.Text {
			o = e.available
		}
		e.mu.Unlock()
		if o.released == nil {
			o = e.describe(ctx, v, *installed, all)
		}
		e.mu.Lock()
		cooled, ready := e.schedule(o, now)
		e.mu.Unlock()
		if ready.After(now) {
			// Wake for the earliest candidate that becomes due.
			e.mu.Lock()
			if e.wakeAt.IsZero() || ready.Before(e.wakeAt) {
				e.wakeAt = ready
			}
			if !cooled.After(now) {
				e.once("window "+v.Text, 24*time.Hour, "%s waits for the window that opens at %s.", v.Text, e.cfg.Window.Text[:5])
			}
			e.mu.Unlock()
			continue
		}
		return o
	}
	return nil
}

// install starts an installation: manual from the app, or automatic.
func (e *Engine) install(ctx context.Context, o *offer, manual bool) error {
	mode := e.mode()
	if mode == "off" {
		return errors.New("Automatic updates are off on this server, so nothing can install. Set them up as the deployment guide describes.")
	}
	e.mu.Lock()
	installing := e.state.Install
	e.mu.Unlock()
	if installing != nil {
		return fmt.Errorf("%s is being installed.", installing.Version)
	}
	if o.version == nil || e.pinned() != (o.digest == "") {
		return errors.New("This update is not eligible. Check for updates again.")
	}
	// Before anything is asked of the platform or the server.
	digest, err := e.installDigest(ctx, o, manual)
	if err != nil {
		return err
	}
	// Even without a signature, a tag must not silently change the selected
	// version. Resolve the digest again before handing a tag to a platform.
	if digest == "" {
		if o.digest != "" {
			current, err := e.registry.Digest(ctx, e.cfg.Tag)
			if err != nil || current != o.digest {
				return errors.New("The image tag changed. Check for updates again.")
			}
		} else {
			info, err := e.registry.Info(ctx, o.Version)
			if err != nil {
				return err
			}
			if info.Version != o.Version {
				return errors.New("The release tag does not match the image version.")
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !manual && (!e.canSchedule(o) || !e.cfg.Window.Contains(e.now().In(e.cfg.Location))) {
		return errors.New("This update is outside the current update policy or maintenance window.")
	}
	if mode != e.mode() || e.pinned() != (o.digest == "") {
		return errors.New("Update settings changed. Check for updates again.")
	}
	if e.installed == nil || o.version.Compare(*e.installed) <= 0 {
		return errors.New("This version is not newer than the installed version.")
	}
	if e.state.Install != nil {
		return fmt.Errorf("%s is being installed.", e.state.Install.Version)
	}
	id := randomID()
	previous := e.state.Installed
	switch {
	case mode == "platform":
		e.logf("Calling the deploy link.")
		// Saved as installed before the call: the platform may stop this
		// container while it answers, and the next start must not deploy the
		// same image again.
		before := e.state.InstalledDigest
		e.state.InstalledDigest = o.digest
		e.save()
		e.mu.Unlock()
		err := e.callHook(ctx)
		e.mu.Lock()
		if err != nil {
			e.state.InstalledDigest = before
			e.state.Last = &Last{Version: o.Version, Result: "failed", Message: err.Error() + " The updater tries again at the next check.", FinishedAt: e.now()}
			e.save()
			e.logf("%s The deployment did not start; trying again in %s.", err.Error(), e.cfg.Interval)
			return err
		}
		e.logf("The platform accepted the deployment.")
		e.state.Last = &Last{Version: o.Version, Result: "accepted", FinishedAt: e.now()}
		if o.version != nil {
			e.installed = o.version
			e.state.Installed = o.version.Text
		}
		e.available = nil
		e.save()
		return nil
	case e.pinned():
		// Saved before the request: if this container stops right after, the
		// next one still knows which result to wait for.
		e.state.Install = &Install{ID: id, Version: o.Version, Previous: previous, StartedAt: e.now(), Manual: manual, StableOnly: manual, Digest: digest, Stage: "requested"}
		if !manual {
			e.state.Install.AutoChannel = e.state.Channel
		}
		if err := e.save(); err != nil {
			e.state.Install = nil
			return fmt.Errorf("Cannot keep the state in %s, so nothing is installed: %v", e.cfg.Trigger, err)
		}
		request := e.state.Install.request()
		if err := writeAtomic(e.path("deploy"), []byte(request), 0o644); err != nil {
			e.state.Install = nil
			e.save()
			return fmt.Errorf("Cannot write to %s: %v", e.cfg.Trigger, err)
		}
		e.state.Install.Published = true
		_ = e.save()
		e.logf("Asking the host to install %s.", o.Version)
	default:
		return errors.New("The host setup changed. Check for updates again.")
	}
	return nil
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *Engine) callHook(ctx context.Context) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.HookURL, nil)
	if err != nil {
		// The error names the link, which may hold a secret.
		return errors.New("DEPLOY_HOOK_URL is not a valid link.")
	}
	if e.cfg.HookToken != "" {
		request.Header.Set("Authorization", "Bearer "+e.cfg.HookToken)
	}
	response, err := e.hook.Do(request)
	if err != nil {
		// The error names the link, which may hold a secret: say less.
		return errors.New("The deploy link did not answer.")
	}
	drain(response)
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("The deploy link answered HTTP %d.", response.StatusCode)
	}
	return nil
}

// finish records the outcome of the running installation. Locked.
func (e *Engine) finish(last Last) {
	e.state.Last = &last
	e.state.Install = nil
	if last.Result == "failed" || last.Result == "rolled-back" {
		message := last.Message
		if message == "" {
			message = "The installation failed."
		}
		e.state.Failed[last.Version] = message
		for _, o := range []*offer{e.available, e.attention, e.main, e.unstable} {
			if o != nil && o.Version == last.Version {
				o.Failed = &message
				o.InstallsAt = nil
			}
		}
	}
	if last.Result == "installed" {
		if v, ok := ParseVersion(last.Version); ok {
			e.installed = &v
			e.state.Installed = v.Text
		}
		e.available, e.attention, e.main, e.unstable = nil, nil, nil, nil
	}
	e.save()
}

// A rejected request never reached the host. A matching marker lets
// the updater report that immediately, even if it just restarted.
func (e *Engine) cancelled(i *Install) bool {
	fields, _ := readFields(e.path("cancelled"))
	return i.ID != "" && fields["id"] == i.ID
}

// rejected ends an installation whose request the host refused. That says
// nothing about the version, of which nothing was pulled or started: it is
// not marked as failed, and the next check may ask again. Locked; not saved.
func (e *Engine) rejected(i *Install, message string) {
	if i.Legacy {
		e.state.InstalledDigest = i.Previous
	}
	e.once("rejected "+i.Version, 24*time.Hour, "The host did not accept the request to install %s, so nothing was installed. An automatic update can be asked for again at the next check.", i.Version)
	e.state.Last = &Last{Version: i.Version, Result: "failed", Message: message, FinishedAt: e.now()}
	e.state.Install = nil
}

// pollHost follows an installation on the host: its stage and its result.
func (e *Engine) pollHost() {
	e.mu.Lock()
	defer e.mu.Unlock()
	install := e.state.Install
	if install == nil {
		return
	}
	pending := exists(e.path("deploy"))
	if !pending && e.cancelled(install) {
		e.rejected(install, "The request no longer matches the approved build. Check for updates again.")
		e.save()
		return
	}
	age := e.now().Sub(install.StartedAt)
	if install.Legacy {
		if !pending && !install.Published {
			// The updater stopped before it wrote the request.
			e.abandon(install)
		} else if !pending {
			e.logf("The host deploys it now.")
			e.finish(Last{Version: install.Version, Result: "accepted", FinishedAt: e.now()})
		} else if age > 10*time.Minute {
			e.abandon(install)
		}
		return
	}
	if progress, ok := readFields(e.path("progress")); ok && progress["id"] == install.ID {
		switch stage := progress["stage"]; stage {
		case "pulling", "backing-up", "starting", "rolling-back":
			if install.Stage != stage {
				install.Stage = stage
				e.save()
			}
		}
	}
	if result, ok := readFields(e.path("result")); ok && result["id"] == install.ID {
		last := Last{Version: install.Version, Result: result["result"], Message: result["message"], FinishedAt: e.now()}
		if seconds, err := parseUnix(result["finished"]); err == nil {
			last.FinishedAt = seconds
		}
		switch last.Result {
		case "installed":
			e.logf("%s is installed.", install.Version)
		case "rolled-back":
			e.logf("%s did not start, so the version before runs again: %s", install.Version, last.Message)
		default:
			last.Result = "failed"
			e.logf("%s did not install: %s", install.Version, last.Message)
		}
		e.finish(last)
		return
	}
	switch {
	case pending && age > 10*time.Minute:
		e.abandon(install)
	case !pending && age > time.Hour:
		e.logf("The host did not report the result of installing %s.", install.Version)
		e.state.Last = &Last{Version: install.Version, Result: "failed",
			Message: fmt.Sprintf("The server did not report a result within an hour. See journalctl -u %s.service.", e.projectHint()), FinishedAt: e.now()}
		e.state.Install = nil
		e.save()
	}
}

// abandon takes back a request that no host picked up. A later check asks
// again.
func (e *Engine) abandon(install *Install) {
	_ = os.Remove(e.path("deploy"))
	if install.Legacy {
		// Nothing was deployed: the next check offers the image again.
		e.state.InstalledDigest = install.Previous
	}
	e.logf("No host picked up the installation of %s.", install.Version)
	e.state.Last = &Last{Version: install.Version, Result: "failed",
		Message:    fmt.Sprintf("The server did not pick up the installation within 10 minutes. Check that %s.path is active (systemctl status %s.path).", e.projectHint(), e.projectHint()),
		FinishedAt: e.now()}
	e.state.Install = nil
	e.save()
}

func parseUnix(text string) (time.Time, error) {
	var seconds int64
	if _, err := fmt.Sscanf(text, "%d", &seconds); err != nil || seconds <= 0 {
		return time.Time{}, errors.New("no time")
	}
	return time.Unix(seconds, 0), nil
}
