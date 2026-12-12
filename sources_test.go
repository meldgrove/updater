package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	builtMain = "0.2.1-main.8"
	builtRC   = "0.2.1-rc.2"
	sourceURL = "https://github.com/meldgrove/app"
)

func testRevision(v string) string { return fmt.Sprintf("%040x", len(v)*7919) }

// Use the engine's verified-digest cache for successful signatures only.
// The real verifier is exercised against recorded bundles in signature_test.
func (h *harness) signedBuild(v string) {
	h.registry.set(v)
	for _, source := range []string{"", sourceURL} {
		h.engine.verdicts[digestOf(v)+" "+source] = attestation{Source: sourceURL}
	}
}

func (h *harness) sourceAPI(replace map[string]string) {
	responses := map[string]string{
		"commits/main":                                `{"sha":"` + testRevision(builtMain) + `"}`,
		"commits/v" + builtRC:                         `{"sha":"` + testRevision(builtRC) + `"}`,
		"commits/v0.2.1":                              `{"sha":"` + testRevision("0.2.1") + `"}`,
		"releases/tags/v" + builtRC:                   `{"tag_name":"v` + builtRC + `","prerelease":true,"draft":false,"published_at":"2026-11-18T12:00:00Z","body":"* Test candidate"}`,
		"compare/v0.2.0..." + testRevision(builtMain): `{"commits":[{"commit":{"message":"Test main"}}]}`,
	}
	for k, v := range replace {
		responses[k] = v
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body := responses[strings.TrimPrefix(r.URL.Path, "/repos/meldgrove/app/")]; body != "" {
			fmt.Fprint(w, body)
			return
		}
		http.NotFound(w, r)
	}))
	h.t.Cleanup(server.Close)
	h.engine.github.api = server.URL
}

func sourceHarness(t *testing.T, env map[string]string) *harness {
	t.Helper()
	h := newHarness(t, env, time.Time{})
	h.registry.set("0.2.0", "0.2.1-preview.9")
	h.signedBuild(builtRC)
	h.signedBuild(builtMain)
	h.sourceAPI(nil)
	if hostCommand(h.trigger, []string{"host-watch", "app", "manual"}) != 0 {
		t.Fatal("host-watch failed")
	}
	h.engine.start()
	return h
}

func TestOneTimeInstall(t *testing.T) {
	for _, v := range []string{builtMain, builtRC} {
		t.Run(v, func(t *testing.T) {
			h := sourceHarness(t, nil)
			h.cycle()
			s := h.status()
			if !s.CanInstallAttention || !s.Automatic || !s.ManualSources || *s.InstalledSource != "stable" || s.AutomaticBlocked != nil || s.Available != nil || s.Attention != nil || h.request() != nil {
				t.Fatalf("status = %+v", s)
			}
			for source, build := range map[string]*Update{"main": s.Main, "unstable": s.Unstable} {
				if build == nil || build.Source != source || !build.Preview || build.Digest != digestOf(build.Version) || build.Revision != testRevision(build.Version) || build.InstallsAt != nil || build.PublishedAt == nil || build.URL == nil || len(build.Notes) != 1 {
					t.Fatalf("%s = %+v", source, build)
				}
			}
			handler := h.engine.Handler(context.Background())
			go h.engine.serveRequests(t)
			defer close(h.engine.requests)
			source := mustVersion(t, v).source()
			for _, invalid := range []selection{{Version: v}, {Version: v, Source: source}, {Version: v, Digest: digestOf(v)}, {v, "preview", digestOf(v)}, {v, source, digestOf("0.2.0")}, {"0.2.1-preview.9", "main", digestOf("0.2.1-preview.9")}} {
				data, _ := json.Marshal(invalid)
				if got := call(t, handler, "POST", "/v1/install", string(data)); got.Code != 409 || h.request() != nil {
					t.Fatalf("%s: %d %s", data, got.Code, got.Body)
				}
			}
			data, _ := json.Marshal(selection{v, source, digestOf(v)})
			if got := call(t, handler, "POST", "/v1/install", string(data)); got.Code != 202 {
				t.Fatalf("%d %s", got.Code, got.Body)
			}
			if got := call(t, handler, "POST", "/v1/install", string(data)); got.Code != 409 {
				t.Fatalf("double submission: %d", got.Code)
			}
			request := h.request()
			if request["version"] != v || request["manual"] != source || request["digest"] != digestOf(v) || !h.status().Installing.Manual {
				t.Fatalf("request: %v", request)
			}
			state := loadState(h.engine.path("state.json"))
			raw, err := os.ReadFile(h.engine.path("deploy"))
			if err != nil || !state.canHandOver(raw) || state.canHandOver(bytes.ReplaceAll(raw, []byte(digestOf(v)), []byte(digestOf("0.2.0")))) || state.canHandOver(append(raw, []byte("version=0.2.0\n")...)) || (State{}).canHandOver(raw) {
				t.Fatalf("invalid handover for %s", raw)
			}
			h.engine.start()
			if h.request() == nil || h.status().Channel != "stable" {
				t.Fatal("restart lost the approved digest")
			}
			if err := os.Remove(h.engine.path("deploy")); err != nil {
				t.Fatal(err)
			}
			h.report("result", "id="+request["id"], "result=rolled-back", "message=unhealthy")
			h.engine.pollHost()
			h.cycle()
			s = h.status()
			if s.Last == nil || s.Last.Result != "rolled-back" || *s.Installed != "0.2.0" || h.request() != nil || s.Channel != "stable" {
				t.Fatalf("rollback: %+v", s)
			}
		})
	}
}

func TestManualBuildMustRemainVerifiable(t *testing.T) {
	for _, tc := range []struct {
		name, v string
		change  func(*harness)
	}{
		{"changed main", builtMain, func(h *harness) { h.sourceAPI(map[string]string{"commits/main": `{"sha":"different"}`}) }},
		{"draft candidate", builtRC, func(h *harness) {
			h.sourceAPI(map[string]string{"releases/tags/v" + builtRC: `{"tag_name":"v` + builtRC + `","published_at":"2026-11-18T12:00:00Z","draft":true,"prerelease":true}`})
		}},
		{"unpublished candidate", builtRC, func(h *harness) { h.sourceAPI(map[string]string{"releases/tags/v" + builtRC: ""}) }},
		{"different candidate commit", builtRC, func(h *harness) { h.sourceAPI(map[string]string{"commits/v" + builtRC: `{"sha":"other"}`}) }},
		{"tag moved", builtMain, func(h *harness) { h.registry.record(builtMain, indexOf(builtRC)) }},
		{"signature missing", builtMain, func(h *harness) {
			delete(h.engine.verdicts, digestOf(builtMain)+" "+sourceURL)
			h.report("allow-unsigned", "version="+builtMain)
		}},
		{"host downgraded", builtRC, func(h *harness) { h.watch(2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := sourceHarness(t, nil)
			h.cycle()
			if h.status().Main == nil || h.status().Unstable == nil {
				t.Fatal("missing initial offers")
			}
			tc.change(h)
			if err := h.engine.manualInstall(context.Background(), selection{tc.v, mustVersion(t, tc.v).source(), digestOf(tc.v)}); err == nil || h.request() != nil {
				t.Fatal("stale install accepted")
			}
			h.cycle()
			s := h.status()
			if tc.v == builtRC && s.Unstable != nil || tc.v == builtMain && s.Main != nil {
				t.Fatalf("stale offer: %+v", s)
			}
		})
	}
}

func TestManualRequiresServerThatCanPin(t *testing.T) {
	for _, mode := range []string{"off", "platform", "old host", "no variable"} {
		t.Run(mode, func(t *testing.T) {
			h := sourceHarness(t, nil)
			switch mode {
			case "off":
				hostCommand(h.trigger, []string{"host-unwatch"})
			case "platform":
				h.engine.cfg.HookURL = "http://127.0.0.1:1"
			case "old host":
				h.watch(2)
			case "no variable":
				h.engine.cfg.VersionVariable = ""
			}
			h.cycle()
			s := h.status()
			if s.CanInstallAttention != (mode == "old host") || s.ManualSources || s.Main != nil || s.Unstable != nil || s.Automatic != (mode == "platform" || mode == "old host") {
				t.Fatalf("status = %+v", s)
			}
			if err := h.engine.manualInstall(context.Background(), selection{builtMain, "main", digestOf(builtMain)}); err == nil || h.request() != nil {
				t.Fatal("unsupported host accepted install")
			}
		})
	}
}

func TestSimultaneousBuilds(t *testing.T) {
	h := sourceHarness(t, nil)
	h.registry.set("0.2.1", "0.3.0")
	h.cycle()
	s := h.status()
	if h.request()["version"] != "0.2.1" || s.Installing.Manual || s.Main == nil || s.Unstable == nil || s.Attention.Version != "0.3.0" {
		t.Fatalf("status = %+v", s)
	}
}

func TestReturnToStable(t *testing.T) {
	for _, v := range []string{builtMain, builtRC, "0.2.1-preview.3"} {
		t.Run(v, func(t *testing.T) {
			h := sourceHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:" + v + "@" + digestOf(v), "COOLDOWN": "2d", "WINDOW": "02:00-03:00"})
			h.signedBuild(v)
			h.signedBuild("0.2.1")
			h.registry.set("0.3.0")
			h.cycle()
			s := h.status()
			if *s.Installed != v || *s.InstalledSource != mustVersion(t, v).source() || s.AutomaticBlocked == nil || !s.Automatic || s.Available == nil || s.Available.InstallsAt != nil || h.request() != nil {
				t.Fatalf("unknown ancestry: %+v", s)
			}
			path := "compare/" + testRevision(v) + "..." + testRevision("0.2.1")
			h.sourceAPI(map[string]string{path: `{"status":"diverged","merge_base_commit":{"sha":"` + testRevision(v) + `"}}`})
			h.cycle()
			if h.status().AutomaticBlocked == nil || h.request() != nil {
				t.Fatal("accepted a diverged commit")
			}
			h.sourceAPI(map[string]string{path: `{"status":"ahead","merge_base_commit":{"sha":"` + testRevision(v) + `"}}`})
			h.cycle()
			if s = h.status(); s.AutomaticBlocked != nil || s.Available.InstallsAt == nil || h.request() != nil {
				t.Fatalf("during cooldown: %+v", s)
			}
			h.clock = h.clock.Add(48 * time.Hour)
			h.cycle()
			if h.request() != nil {
				t.Fatal("installed outside window")
			}
			h.clock = h.clock.Add(14 * time.Hour)
			h.cycle()
			if req := h.request(); req["version"] != "0.2.1" || req["digest"] != digestOf("0.2.1") || req["manual"] != "" || h.status().Installing.Manual {
				t.Fatalf("after cooldown %+v, request %v", h.status(), req)
			}
		})
	}
}

func TestChangedBuildDigestNeedsFreshApproval(t *testing.T) {
	h := sourceHarness(t, nil)
	h.cycle()
	next := bytes.ReplaceAll(indexOf(builtMain), []byte("10:00:00Z"), []byte("11:00:00Z"))
	digest := h.registry.record(builtMain, next)
	h.engine.verdicts[digest+" "+sourceURL] = attestation{Source: sourceURL}
	selection := selection{builtMain, "main", digestOf(builtMain)}
	if err := h.engine.manualInstall(context.Background(), selection); err == nil || h.request() != nil {
		t.Fatal("the build digest changed after approval")
	}
	h.cycle()
	if h.status().Main == nil || h.status().Main.Digest != digest {
		t.Fatal("a fresh check should show the replacement")
	}
	if err := h.engine.manualInstall(context.Background(), selection); err == nil || h.request() != nil {
		t.Fatal("accepted an obsolete digest")
	}
}

func TestBuildMetadataAndHostCapability(t *testing.T) {
	for _, pair := range [][2]string{{sourceURL, "https://github.com/meldgrove/other"}, {builtMain, builtRC}, {testRevision(builtMain), "ab1234"}, {"2026-11-10T10:00:00Z", ""}} {
		t.Run(pair[1], func(t *testing.T) {
			h := sourceHarness(t, nil)
			data := bytes.ReplaceAll(indexOf(builtMain), []byte(pair[0]), []byte(pair[1]))
			digest := h.registry.record(builtMain, data)
			h.engine.verdicts[digest+" "+sourceURL] = attestation{Source: sourceURL}
			h.cycle()
			if s := h.status(); s.Main != nil || s.Unstable == nil {
				t.Fatalf("invalid build should only suppress main: %+v", s)
			}
		})
	}
	h := sourceHarness(t, nil)
	h.cycle()
	if code := allowUnsigned(h.trigger, builtRC); code == 0 {
		t.Fatal("an operator can disable verification for a candidate")
	}
	if code := hostCommand(h.trigger, []string{"host-watch", "app"}); code != 0 {
		t.Fatal("host-watch failed")
	}
	if s := h.status(); s.ManualSources || s.Unstable != nil || s.Main != nil {
		t.Fatalf("stale capability: %+v", s)
	}
}

func TestCompatibleApprovalLostAfterCheck(t *testing.T) {
	h := sourceHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:" + builtMain + "@" + digestOf(builtMain)})
	h.signedBuild("0.2.1")
	path := "compare/" + testRevision(builtMain) + "..." + testRevision("0.2.1")
	h.sourceAPI(map[string]string{path: `{"status":"ahead","merge_base_commit":{"sha":"` + testRevision(builtMain) + `"}}`})
	h.engine.check(context.Background())
	if h.status().AutomaticBlocked != nil {
		t.Fatal("signed release should have been eligible")
	}
	h.sourceAPI(nil)
	h.engine.autoInstall(context.Background())
	if h.request() != nil || h.status().AutomaticBlocked == nil || h.status().Available.InstallsAt != nil {
		t.Fatal("kept the Stable install scheduled after compatibility check failed")
	}
}

func TestHostRejectsChangedRequest(t *testing.T) {
	for _, restart := range []bool{false, true} {
		h := sourceHarness(t, nil)
		h.cycle()
		if err := h.engine.manualInstall(context.Background(), selection{builtMain, "main", digestOf(builtMain)}); err != nil {
			t.Fatal(err)
		}
		h.report("deploy", "protocol=2", "id="+h.request()["id"], "version="+builtMain, "digest="+digestOf(builtRC), "manual=main")
		if hostCommand(h.trigger, []string{"host-request"}) != 0 {
			t.Fatal("host-request failed")
		}
		if restart {
			h.engine.start()
		} else {
			h.engine.pollHost()
		}
		if s := h.status(); s.Installing != nil || s.Last == nil || s.Last.Result != "failed" || h.request() != nil {
			t.Fatalf("restart=%v: %+v", restart, s)
		}
	}
}

func TestOldSignedStableHandover(t *testing.T) {
	job := Install{Version: "0.2.1", ID: "abc", StableOnly: true}
	state := State{Channel: "stable", Install: &job}
	request := job.request() + "digest=" + digestOf(job.Version) + "\n"
	if !state.canHandOver([]byte(request)) || state.canHandOver([]byte(request+"version=0.2.0\n")) {
		t.Fatal("invalid migration of a signed Stable request")
	}
}
