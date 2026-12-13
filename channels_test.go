package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"
)

func (h *harness) choose(want string, code int) {
	h.t.Helper()
	handler := h.engine.Handler(context.Background())
	got := call(h.t, handler, "POST", "/v1/channel", fmt.Sprintf(`{"channel":%q}`, want))
	if got.Code != code {
		h.t.Fatalf("choose %q: %d %s", want, got.Code, got.Body)
	}
	if code == http.StatusOK {
		var status Status
		if err := json.Unmarshal(got.Body.Bytes(), &status); err != nil || status.Channel != want || loadState(h.engine.path("state.json")).Channel != want {
			h.t.Fatalf("choose %q: %v %s", want, err, got.Body)
		}
	}
}

func TestManualChannel(t *testing.T) {
	h := sourceHarness(t, nil)
	h.registry.set("0.2.1")
	h.engine.check(context.Background())
	go h.engine.serveRequests(t)
	defer close(h.engine.requests)
	h.choose("manual", 200)
	if h.status().Available.InstallsAt != nil || h.status().Automatic || h.request() != nil {
		t.Fatal("stable installation still scheduled")
	}
	h.engine.start()
	h.cycle()
	handler := h.engine.Handler(context.Background())
	if got := call(t, handler, "POST", "/v1/check", ""); got.Code != 200 {
		t.Fatalf("check: %d %s", got.Code, got.Body)
	}
	s := h.status()
	if s.Channel != "manual" || s.Automatic || s.AutomaticBlocked != nil || h.request() != nil || s.Available == nil || s.Main == nil || s.Unstable == nil {
		t.Fatalf("manual: %+v", s)
	}
	for _, o := range []*Update{s.Available, s.Main, s.Unstable} {
		if o.InstallsAt != nil {
			t.Fatalf("%s scheduled while manual", o.Version)
		}
	}
	if got := call(t, handler, "POST", "/v1/install", `{"version":"0.2.1"}`); got.Code != 202 || h.request()["version"] != "0.2.1" || !h.status().Installing.Manual {
		t.Fatalf("manual install: %d %s", got.Code, got.Body)
	}
	h.choose("stable", 409)
	if h.status().Channel != "manual" {
		t.Fatal("channel changed during install")
	}
}

func TestPlatformManualChannel(t *testing.T) {
	calls := 0
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer hook.Close()
	h := newHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:0.2", "DEPLOY_HOOK_URL": hook.URL}, time.Time{})
	h.registry.point("0.2", "0.2.0")
	h.engine.start()
	h.cycle()
	go h.engine.serveRequests(t)
	defer close(h.engine.requests)
	h.choose("unstable", 409)
	h.choose("main", 409)
	h.choose("manual", 200)
	h.registry.point("0.2", "0.2.1")
	h.cycle()
	if s := h.status(); s.Automatic || s.Available == nil || s.Available.InstallsAt != nil || calls != 0 {
		t.Fatalf("platform manual: %+v", s)
	}
	if err := h.engine.manualInstall(context.Background(), selection{Version: "0.2.1"}); err != nil || calls != 1 {
		t.Fatalf("manual hook: %d calls, error %v", calls, err)
	}
}

func TestChannelCapabilities(t *testing.T) {
	h := sourceHarness(t, nil)
	go h.engine.serveRequests(t)
	defer close(h.engine.requests)
	for _, kind := range []string{"host", "old", "platform", "off"} {
		want := []string{"stable", "manual"}
		switch kind {
		case "host":
			want = []string{"stable", "unstable", "main", "manual"}
		case "old":
			h.watch(2)
		case "platform":
			h.engine.cfg.HookURL = "http://127.0.0.1:1"
		case "off":
			h.engine.cfg.HookURL = ""
			hostCommand(h.trigger, []string{"host-unwatch"})
			want = []string{}
		}
		var status struct{ Channels []string }
		response := call(t, h.engine.Handler(context.Background()), "GET", "/v1/status", "")
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || status.Channels == nil || !slices.Equal(status.Channels, want) || (h.status().ChannelLocked != nil) != (kind == "off") {
			t.Fatalf("%s: %v %s", kind, err, response.Body)
		}
		for _, channel := range []string{"stable", "unstable", "main", "manual", "preview"} {
			code := 409
			if slices.Contains(want, channel) {
				code = 200
			}
			h.choose(channel, code)
		}
	}
}

func TestFailedChannelSave(t *testing.T) {
	h := sourceHarness(t, nil)
	go h.engine.serveRequests(t)
	defer close(h.engine.requests)
	if err := os.Rename(h.engine.path("state.json"), h.engine.path("saved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.engine.path("state.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.choose("manual", 500)
	if h.status().Channel != "stable" {
		t.Fatal("failed save changed the active channel")
	}
}

// A signed installed image and a published commit chain. The fake registry
// keeps ordinary main builds unmarked to cover older workflows too.
func (h *harness) signedMain(base string) string {
	data := bytes.Replace(indexOf(builtMain), []byte(`"annotations":{`), []byte(`"annotations":{"io.meldgrove.upgrade-base":"`+base+`",`), 1)
	digest := h.registry.record(builtMain, data)
	h.engine.verdicts[digest+" "+sourceURL] = attestation{Source: sourceURL}
	return digest
}

func (h *harness) ancestry(before string, versions ...string) {
	h.signedBuild(before)
	base := testRevision(before)
	replies := map[string]string{"commits/v" + before: `{"sha":"` + base + `"}`}
	for _, v := range versions {
		replies["compare/"+base+"..."+testRevision(v)] = `{"status":"ahead","merge_base_commit":{"sha":"` + base + `"}}`
	}
	h.sourceAPI(replies)
}

func TestAutomaticBuilds(t *testing.T) {
	for _, tc := range []struct {
		name, channel, version string
		stableAvailable        bool
	}{
		{"candidate", "unstable", builtRC, false},
		{"final supersedes candidate", "unstable", "0.2.1", true},
		{"main ignores release", "main", builtMain, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := sourceHarness(t, map[string]string{"COOLDOWN": "3d", "WINDOW": "12:30-13:00"})
			h.ancestry("0.2.0", builtRC, builtMain)
			mainDigest := h.signedMain("none")
			if tc.stableAvailable {
				h.signedBuild("0.2.1")
			}
			h.registry.set("0.3.0")
			if tc.channel == "unstable" {
				h.registry.set("0.3.0-rc.1")
			}
			go h.engine.serveRequests(t)
			defer close(h.engine.requests)
			h.choose(tc.channel, 200)
			if h.request() != nil {
				t.Fatal("choosing a mode started an install")
			}
			h.engine.start()
			h.cycle()
			s := h.status()
			if s.Channel != tc.channel || !s.Automatic || s.AutomaticBlocked != nil || s.Cooldown != nil || h.request() != nil || s.Main == nil || s.Unstable == nil || s.Attention == nil || s.Attention.InstallsAt != nil {
				t.Fatalf("before window: %+v", s)
			}
			for _, offer := range []*Update{s.Main, s.Unstable, s.Available} {
				if offer == nil {
					continue
				}
				if (offer.InstallsAt != nil) != (offer.Version == tc.version) || offer.InstallsAt != nil && !offer.InstallsAt.Equal(h.clock.Add(30*time.Minute)) {
					t.Fatalf("offer %+v, want only %s scheduled", offer, tc.version)
				}
			}
			if next := h.engine.nextCheck(); next != 30*time.Minute+time.Second {
				t.Fatalf("next check %v", next)
			}
			h.clock = h.clock.Add(30 * time.Minute)
			h.cycle()
			digest := digestOf(tc.version)
			if tc.version == builtMain {
				digest = mainDigest
			}
			if req := h.request(); req["version"] != tc.version || req["digest"] != digest || h.status().Installing.Manual {
				t.Fatalf("automatic request %+v", req)
			}
			h.engine.start()
			job := loadState(h.engine.path("state.json"))
			data, err := os.ReadFile(h.engine.path("deploy"))
			if err != nil || !job.canHandOver(data) || job.canHandOver(bytes.ReplaceAll(data, []byte(digest), []byte(digestOf("0.2.0")))) {
				t.Fatalf("bad handover: %s (%v)", data, err)
			}
			job.Channel = "manual"
			if job.canHandOver(data) {
				t.Fatal("handed over a request after the policy changed")
			}
			if hostCommand(h.trigger, []string{"host-request"}) != 0 || h.request() != nil || exists(h.engine.path("cancelled")) {
				t.Fatal("host refused the approved request")
			}
			h.report("result", "id="+job.Install.ID, "result=rolled-back")
			h.engine.pollHost()
			h.cycle()
			if h.request() != nil {
				t.Fatal("retried failed build")
			}
		})
	}
}

func TestMainUpgradeBase(t *testing.T) {
	for _, tc := range []struct {
		base    string
		allowed bool
	}{
		{"", false}, {"unknown", false}, {testRevision(builtMain), false}, {testRevision("0.2.0"), true}, {testRevision("ancestor"), true},
	} {
		t.Run(tc.base, func(t *testing.T) {
			h := sourceHarness(t, nil)
			h.signedBuild("0.2.0")
			before := testRevision("0.2.0")
			ancestor := testRevision("ancestor")
			h.sourceAPI(map[string]string{
				"commits/v0.2.0": `{"sha":"` + before + `"}`,
				"compare/" + before + "..." + testRevision(builtMain): `{"status":"ahead","merge_base_commit":{"sha":"` + before + `"}}`,
				"compare/" + ancestor + "..." + before:                `{"status":"ahead","merge_base_commit":{"sha":"` + ancestor + `"}}`,
			})
			if tc.base != "" {
				h.signedMain(tc.base)
			}
			if err := h.engine.setChannel("main"); err != nil {
				t.Fatal(err)
			}
			h.cycle()
			s := h.status()
			if s.Main == nil || (s.AutomaticBlocked == nil) != tc.allowed || (h.request() != nil) != tc.allowed || (s.Main.InstallsAt != nil) != tc.allowed {
				t.Fatalf("main marker %q, status %+v", tc.base, s)
			}
			if !tc.allowed {
				if err := h.engine.manualInstall(context.Background(), selection{builtMain, "main", s.Main.Digest}); err != nil || h.status().Channel != "main" || !h.status().Installing.Manual {
					t.Fatalf("manual: %v", err)
				}
			}
		})
	}
}

func TestAutomaticBuildRevalidation(t *testing.T) {
	for _, change := range []string{"main moved", "missing ancestry", "tag changed", "host changed", "window closed", "switched to manual"} {
		t.Run(change, func(t *testing.T) {
			h := sourceHarness(t, map[string]string{"WINDOW": "11:00-13:00"})
			h.ancestry("0.2.0", builtMain)
			h.signedMain("none")
			if err := h.engine.setChannel("main"); err != nil {
				t.Fatal(err)
			}
			h.engine.check(context.Background())
			if h.status().Main.InstallsAt == nil {
				t.Fatal("no initial schedule")
			}
			switch change {
			case "main moved":
				h.sourceAPI(map[string]string{"commits/main": `{"sha":"changed"}`})
			case "missing ancestry":
				h.ancestry("0.2.0")
			case "tag changed":
				h.signedMain("unknown")
			case "host changed":
				h.watch(2)
			case "window closed":
				h.clock = h.clock.Add(time.Hour)
			case "switched to manual":
				if err := h.engine.setChannel("manual"); err != nil {
					t.Fatal(err)
				}
			}
			h.engine.autoInstall(context.Background())
			if h.request() != nil {
				t.Fatal("a stale build installed")
			}
		})
	}
}

func TestFollowingPinnedMain(t *testing.T) {
	const previous = "0.2.0-main.11"
	h := sourceHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:" + previous + "@" + digestOf(previous)})
	h.ancestry(previous, builtMain)
	h.signedMain("none")
	if err := h.engine.setChannel("main"); err != nil {
		t.Fatal(err)
	}
	h.cycle()
	if h.request()["version"] != builtMain {
		t.Fatalf("did not follow signed pinned build: %+v", h.status())
	}
}

func TestUnstableReturnsToStableWithoutCooldown(t *testing.T) {
	h := sourceHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:" + builtRC + "@" + digestOf(builtRC), "COOLDOWN": "3d"})
	h.signedBuild("0.2.1")
	if err := h.engine.setChannel("unstable"); err != nil {
		t.Fatal(err)
	}
	h.cycle()
	if h.request() != nil || h.status().AutomaticBlocked == nil {
		t.Fatal("unproven ancestry should block installation")
	}
	h.ancestry(builtRC, "0.2.1")
	h.watch(2)
	h.cycle()
	if h.request() != nil || h.status().AutomaticBlocked == nil || h.status().Channel != "unstable" {
		t.Fatal("lost capability should pause the selected mode")
	}
	if hostCommand(h.trigger, []string{"host-watch", "app", "manual"}) != 0 {
		t.Fatal("host setup failed")
	}
	h.cycle()
	if h.request()["version"] != "0.2.1" || h.request()["digest"] != digestOf("0.2.1") {
		t.Fatalf("expected verified final release, got %v", h.request())
	}
}
