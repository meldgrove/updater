package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A saved Preview preference must not let an older updater's unclaimed
// request install during migration, even if it is a release in a new series.
func TestMigratePreview(t *testing.T) {
	for _, version := range []string{"0.2.1-preview.2", "0.2.1-main.1", "0.2.1-rc.1", "0.3.0", "0.2.1"} {
		t.Run(version, func(t *testing.T) {
			h := newHarness(t, map[string]string{"COOLDOWN": "3d"}, time.Time{})
			h.watch(2)
			h.registry.set("0.2.0", "0.2.1", "0.2.2-preview.2", "0.3.0")
			h.report("deploy", "protocol=2", "id=abc", "version="+version)
			s := State{Format: stateFormat, Image: h.engine.cfg.Image, Channel: "preview", Installed: "0.2.0", Install: &Install{Version: version, ID: "abc", Published: true, StartedAt: h.clock}}
			if err := s.save(h.engine.path("state.json")); err != nil {
				t.Fatal(err)
			}
			h.engine.start()
			h.cycle()
			got := h.status()
			if got.Channel != "stable" || h.request() != nil || got.Installing != nil || got.Available == nil || got.Available.Version != "0.2.1" || got.Attention == nil || got.Attention.Version != "0.3.0" {
				t.Fatalf("status = %+v, request = %+v", got, h.request())
			}
			if s := loadState(h.engine.path("state.json")); s.Channel != "stable" || s.Install != nil {
				t.Fatalf("saved state = %+v", s)
			}
			h.clock = h.clock.Add(4 * 24 * time.Hour)
			h.cycle()
			if got := h.request()["version"]; got != "0.2.1" {
				t.Fatalf("after cooldown got %q", got)
			}
		})
	}
}

func TestAutomaticAlwaysUsesStable(t *testing.T) {
	h := newHarness(t, nil, time.Time{})
	h.registry.set("0.2.0", "0.2.1", "0.2.2-preview.1", "0.2.2-main.1", "0.2.2-rc.1", "0.3.0")
	h.watch(2)
	h.engine.start()
	h.engine.state.Channel = "preview"
	h.cycle()
	if got := h.request()["version"]; got != "0.2.1" {
		t.Fatalf("got %q", got)
	}
}

func TestPlatformIgnoresUnsafeImages(t *testing.T) {
	for _, tt := range []struct{ tag, version string }{
		{"latest", "0.2.1-preview.2"}, {"latest", "0.2.1-main.1"}, {"latest", "0.2.1-rc.1"}, {"latest", "0.3.0"}, {"latest", ""}, {"main", "0.2.1"}, {"preview", "0.2.1"}, {"0.2", "0.3.0"}, {"0.2", "0.1.9"},
	} {
		t.Run(tt.tag+"/"+tt.version, func(t *testing.T) {
			calls := 0
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
			defer hook.Close()
			h := newHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:" + tt.tag, "DEPLOY_HOOK_URL": hook.URL}, time.Time{})
			h.registry.set("0.2.0", tt.version)
			h.registry.point(tt.tag, "0.2.0")
			h.engine.start()
			h.cycle()
			h.registry.point(tt.tag, tt.version)
			h.cycle()
			if calls != 0 {
				t.Fatalf("deployments %d", calls)
			}
		})
	}
}

func TestMovingTagRecheckedBeforeInstall(t *testing.T) {
	calls := 0
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer hook.Close()
	h := newHarness(t, map[string]string{"IMAGE": "REGISTRY/meldgrove/app:0.2", "DEPLOY_HOOK_URL": hook.URL}, time.Time{})
	h.registry.set("0.2.0", "0.2.1")
	h.registry.point("0.2", "0.2.0")
	h.engine.start()
	h.cycle()
	h.registry.point("0.2", "0.2.1")
	h.engine.check(context.Background())
	if o := h.status().Available; o == nil || o.InstallsAt == nil {
		t.Fatal("no Stable release scheduled")
	}
	h.registry.point("0.2", "0.2.2-main.3")
	h.engine.autoInstall(context.Background())
	if calls != 0 {
		t.Fatal("the moving tag was deployed after it changed")
	}
}

func TestRejectedBeforeStartup(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		h := newHarness(t, nil, time.Time{})
		i := &Install{ID: "abc", Version: "0.2.1-preview.1", Legacy: legacy, Published: true, StartedAt: h.clock}
		state := State{Format: stateFormat, Channel: "preview", Image: h.engine.cfg.Image, Install: i}
		if err := state.save(h.engine.path("state.json")); err != nil {
			t.Fatal(err)
		}
		if legacy {
			h.report("deploy", digestOf(i.Version))
		} else {
			h.report("deploy", "protocol=2", "id="+i.ID, "version="+i.Version)
		}
		if code := hostCommand(h.trigger, []string{"host-request"}); code != 0 || exists(h.engine.path("deploy")) {
			t.Fatal("old request was not discarded")
		}
		h.engine.start()
		if s := h.status(); s.Installing != nil || s.Last == nil || s.Last.Result != "failed" {
			t.Fatalf("legacy=%v, status=%+v", legacy, s)
		}
	}
}
