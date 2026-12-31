package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/testenv"
)

// dshHome is a temp home a dsh test runs in, with magpie's own files kept
// under it: the env vars point at it, and it is given up before the test
// returns. Its removal is tried here until it is really gone, for a short
// while: Save replaces providers.json by renaming a file over it, and on
// Windows a scanner holding the file that was just renamed over keeps its
// entry listed while it is pending deletion, so .config/magpie reads as
// not empty for a moment — t.TempDir's own cleanup retries a sharing
// violation but not a "not empty" one, and gave up on that once (test
// passed, process failed; once on a Windows box, #2982). Past the short
// wait the folder is left to t.TempDir's cleanup, which reports what it
// sees.
func dshTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Cleanup(func() {
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if err := os.RemoveAll(home); err == nil || time.Now().After(end) {
				return
			}
		}
	})
	return home
}

func TestDsh(t *testing.T) {
	home := dshTempHome(t)
	if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".dsh", "config.yaml")
	a := dsh(home)
	f := a.Field("model")
	read := func() string { b, _ := os.ReadFile(path); return string(b) }

	// nothing there, nothing written
	if err := f.Set(""); err != nil || f.Get() != "" {
		t.Fatalf("empty: %v %q", err, f.Get())
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("reset wrote a file")
	}

	own := "# mine\n- id: tools\n  config:\n    disabled: []\n\n- id: llm-deepseek\n  config:\n    thinking: disabled\n    reasoningEffort: \"off\"\n"
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(own), 0o644)

	if err := f.Set("magpie/deepseek/pro"); err != nil {
		t.Fatal(err)
	}
	s := read()
	for _, want := range []string{"# mine", "- id: tools", "- id: llm-deepseek # magpie", `baseURL: "http://`, `apiKey: "magpie"`, `- id: "deepseek/flash"`, "- id: agent-loop # magpie", `model: "deepseek/pro"`, "cwd: !!js process.cwd()", "- id: api-gateway # magpie"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "thinking: disabled") || strings.Count(s, "id: llm-deepseek") != 1 {
		t.Fatalf("the user's entry should be replaced:\n%s", s)
	}
	if f.Get() != "magpie/deepseek/pro" {
		t.Fatalf("get: %q", f.Get())
	}

	// dsh's own model: the user's endpoint entry comes back
	if err := f.Set("deepseek-v4-flash"); err != nil {
		t.Fatal(err)
	}
	s = read()
	if f.Get() != "deepseek-v4-flash" || !strings.Contains(s, "thinking: disabled") || strings.Contains(s, "llm-deepseek # magpie") || strings.Contains(s, "api-gateway") {
		t.Fatalf("own model: %q\n%s", f.Get(), s)
	}

	// through magpie again, then back to dsh as it ships
	if err := f.Set("magpie/deepseek/flash"); err != nil {
		t.Fatal(err)
	}
	if err := f.Set(""); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != own {
		t.Fatalf("reset should leave the user's file as it was:\n%s", got)
	}

	if err := f.Set("magpie/nope/x"); err == nil {
		t.Fatal("unknown catalog model accepted")
	}

	// a file magpie cannot read as a list is left alone
	os.WriteFile(path, []byte("llm-deepseek:\n  x: 1\n"), 0o644)
	if err := f.Set("magpie/deepseek/pro"); err == nil {
		t.Fatal("a mapping was edited as a list")
	}
}

// Since 0.1.5 each profile has its own patch list, the key is a credential
// and new sessions start on agent-default-model.
func TestDshProfiles(t *testing.T) {
	home := dshTempHome(t)
	if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".dsh")
	template := "# Your patch layer for this dsh profile.\n[]\n"
	web, desktop := filepath.Join(dir, "profiles", "web", "cordis.patch.yml"), filepath.Join(dir, "profiles", "desktop", "cordis.patch.yml")
	for _, p := range []string{web, desktop} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(template), 0o644)
	}
	legacy := filepath.Join(dir, "config.yaml")
	os.WriteFile(legacy, []byte("- id: agent-loop # magpie\n  config:\n    agents: []\n"), 0o644)
	settings := filepath.Join(dir, "settings.yaml")
	os.WriteFile(settings, []byte("ui:\n  theme: dark\nagent-default-model:\n  provider: deepseek-official\n  model: deepseek-flash\n"), 0o644)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	f := dsh(home).Field("model")
	if f.Get() != "deepseek-flash" {
		t.Fatalf("the model picked in dsh: %q", f.Get())
	}
	if err := f.Set("magpie/deepseek/pro"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{web, desktop} {
		s := read(p)
		for _, want := range []string{"# Your patch layer", "- id: llm-pi-ai # magpie", "    providers:\n      magpie:\n", "apiKeyEnv: " + dshKeyRef, "baseURL: http://", "- id: agent-default-model # magpie", "provider: magpie", `model: "deepseek/pro"`} {
			if !strings.Contains(s, want) {
				t.Fatalf("missing %q in %s:\n%s", want, p, s)
			}
		}
		if strings.Contains(s, "[]") || strings.Contains(s, "apiKey:") || strings.Contains(s, "agent-loop") || strings.Contains(s, "llm-deepseek") {
			t.Fatalf("%s:\n%s", p, s)
		}
	}
	if got := read(legacy); got != "[]\n" {
		t.Fatalf("config.yaml should lose magpie's entries: %q", got)
	}
	if !strings.Contains(read(filepath.Join(dir, ".env")), dshKeyRef+"=magpie") {
		t.Fatal("no key for the gateway")
	}
	if s := read(settings); strings.Contains(s, "agent-default-model") || !strings.Contains(s, "theme: dark") {
		t.Fatalf("settings:\n%s", s)
	}
	if f.Get() != "magpie/deepseek/pro" {
		t.Fatalf("get: %q", f.Get())
	}

	if err := f.Set("deepseek-v4-pro"); err != nil {
		t.Fatal(err)
	}
	if s := read(web); strings.Contains(s, "llm-pi-ai") || !strings.Contains(s, "provider: deepseek-official") || !strings.Contains(s, `model: "deepseek-v4-pro"`) || f.Get() != "deepseek-v4-pro" {
		t.Fatalf("own model: %q\n%s", f.Get(), s)
	}
	if strings.Contains(read(filepath.Join(dir, ".env")), dshKeyRef) {
		t.Fatal("the key outlived the gateway")
	}

	if err := f.Set(""); err != nil {
		t.Fatal(err)
	}
	if got := read(web); got != template {
		t.Fatalf("reset should leave the template as it was:\n%q", got)
	}
}

func TestDshSettingsEndpoint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.yaml")
	os.WriteFile(p, []byte("ui:\n  theme: dark\nllm-deepseek:\n  thinking: enabled\n"), 0o644)
	if dshSettingsEndpoint(p) {
		t.Fatal("thinking alone is not an endpoint")
	}
	os.WriteFile(p, []byte("llm-deepseek:\n  baseURL: https://x\nui:\n  apiKey: y\n"), 0o644)
	if !dshSettingsEndpoint(p) {
		t.Fatal("baseURL missed")
	}
}

// Without them dsh takes every model for a text-only one with a million
// tokens of context and 256K out. A reply limit under what dsh asks
// unlisted is listed whole (dshRouteMaxTokens).
func TestDshModelLimits(t *testing.T) {
	dshTempHome(t)
	visionOff(t) // else v/see describes images to v/plain, which takes them then
	if err := provider.Save(provider.Provider{ID: "v", Name: "V", Chat: "https://example.test/v1", Key: "k", Models: []string{"see", "plain"}}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive("v", "https://example.test/v1", []catalog.Model{
		{ID: "see", Name: "see", Images: true, ImageInput: imageInputBool(true), Context: 1000000, Output: 16384},
		{ID: "plain", Name: "plain", ImageInput: imageInputBool(false)},
	}); err != nil {
		t.Fatal(err)
	}
	b, _ := yaml.Marshal(dshRouteConfig(magpieModels("dsh"), "", gateway.URL()))
	s := string(b)
	want := `    - id: v/see
      name: see · V
      contextWindow: 1000000
      maxTokens: 16384
      input: [text, image]
    - id: v/plain
      name: plain · V
      input: [text]`
	if !strings.Contains(s, want) || strings.Count(s, "contextWindow") != 1 {
		t.Fatalf("models:\n%s", s)
	}
}

// The desktop app's profile made after the web's was set up (Discord 莫:
// the web version lists magpie's models, the desktop one DeepSeek's alone)
// is reported and, on the next sync, given the model the web's has.
func TestDshProfileMadeLater(t *testing.T) {
	home := dshTempHome(t)
	if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".dsh")
	template := "# Your patch layer for this dsh profile.\n[]\n"
	web, desktop, mine := filepath.Join(dir, "profiles", "web", "cordis.patch.yml"), filepath.Join(dir, "profiles", "desktop", "cordis.patch.yml"), filepath.Join(dir, "profiles", "mine", "cordis.patch.yml")
	os.MkdirAll(filepath.Dir(web), 0o755)
	os.WriteFile(web, []byte(template), 0o644)
	a := dsh(home)
	if err := a.Field("model").Set("magpie/deepseek/pro"); err != nil {
		t.Fatal(err)
	}
	if d := a.Check(); d != "" {
		t.Fatalf("wired: %s", d)
	}
	// dsh's desktop app opened for the first time, and a profile with the
	// user's own llm-deepseek
	own := "- id: llm-deepseek\n  config:\n    baseURL: https://example.com\n"
	for p, body := range map[string]string{desktop: template, mine: own} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	if d := a.Check(); !strings.Contains(d, "desktop profile") {
		t.Fatalf("the new profile isn't reported: %q", d)
	}
	if err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(desktop)
	for _, want := range []string{"- id: llm-pi-ai # magpie", "apiKeyEnv: " + dshKeyRef, "- id: agent-default-model # magpie", `model: "deepseek/pro"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %q in the desktop profile:\n%s", want, b)
		}
	}
	// dsh's own DeepSeek row, pointed elsewhere by the user, is no longer
	// magpie's to take: the profile gets magpie's route beside it
	b, _ = os.ReadFile(mine)
	if !strings.HasPrefix(string(b), own) || !strings.Contains(string(b), "- id: llm-pi-ai # magpie") {
		t.Fatalf("the user's own entry was changed:\n%s", b)
	}
	if d := a.Check(); d != "" {
		t.Fatalf("after the sync: %s", d)
	}
}

// A dsh before 0.1.5 keeps its endpoint in config.yaml. With no catalog there
// is nothing to write into that entry, so the effort change is refused rather
// than blanking the models magpie put there.
func TestDshSetEffortLeavesALegacyEntryWithNoCatalogAlone(t *testing.T) {
	home := dshTempHome(t)
	if n := len(magpieModels("dsh")); n != 0 {
		t.Fatalf("a catalog to write from: %d models", n)
	}
	dir := filepath.Join(home, ".dsh")
	path := filepath.Join(dir, "config.yaml")
	own := "# mine\n- id: llm-deepseek # magpie\n  config:\n    models:\n      - id: \"deepseek/pro\"\n"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(own), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dshSetEffort(here(""), dir, "high", gateway.URL(), ""); err == nil {
		t.Fatal("an empty catalog should refuse the write")
	}
	if b, _ := os.ReadFile(path); string(b) != own {
		t.Fatalf("the file changed:\n%s", b)
	}
}

// With a catalog the legacy entry is rewritten as before.
func TestDshSetEffortWritesALegacyEntryWithTheCatalog(t *testing.T) {
	home := dshTempHome(t)
	if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".dsh")
	path := filepath.Join(dir, "config.yaml")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# mine\n- id: llm-deepseek # magpie\n  config:\n    models:\n      - id: \"deepseek/pro\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dshSetEffort(here(""), dir, "high", gateway.URL(), ""); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	for _, want := range []string{"# mine", "- id: llm-deepseek # magpie", "reasoningEffort: high", `- id: "deepseek/pro"`, `- id: "deepseek/flash"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in\n%s", want, s)
		}
	}
}

// MisakaNatsuxun on Discord (10-23): a custom OpenAI-compatible provider
// serving deepseek-v4.1-flash-free, set to 1M for all of its models in the
// editor's Advanced → Context window, still had dsh told 200K, the window
// models.dev gives that id under opencode alone. The relay's list says no
// window, so the user's 1M is what dsh is told, and maxTokens follows from
// it (dshRouteMaxTokens). The models.dev bytes are opencode's own entry.
func TestDshToldTheWindowSetForACustomProvider(t *testing.T) {
	dshTempHome(t)
	if err := os.MkdirAll(filepath.Dir(catalog.CachePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalog.CachePath(), []byte(`{"opencode":{"models":{
	  "deepseek-v4.1-flash-free":{"id":"deepseek-v4.1-flash-free","name":"DeepSeek V4.1 Flash Free","reasoning":true,"tool_call":true,
	    "modalities":{"input":["text"],"output":["text"]},"limit":{"context":200000,"output":32000}}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	catalog.Reset()
	t.Cleanup(catalog.Reset)
	for _, c := range []struct {
		cx            map[string]int
		window, limit int
	}{
		{nil, 200000, 32000},
		{map[string]int{"*": 1000000}, 1000000, 32000},
		{map[string]int{"deepseek-v4.1-flash-free": 1000000}, 1000000, 32000},
		// 32000 listed on 128000 would have dsh compact at under half of
		// where it does without it (dshRouteMaxTokens)
		{map[string]int{"*": 128000}, 128000, 0},
	} {
		if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Chat: "https://relay.test/v1", Key: "k",
			Models: []string{"deepseek-v4.1-flash-free"}, Contexts: c.cx}); err != nil {
			t.Fatal(err)
		}
		r := dshRouteConfig(magpieModels("dsh"), "", gateway.URL())
		if len(r.Models) != 1 || r.Models[0].ID != "relay/deepseek-v4.1-flash-free" {
			t.Fatalf("%v: models %+v", c.cx, r.Models)
		}
		if m := r.Models[0]; m.ContextWindow != c.window || m.MaxTokens != c.limit {
			t.Errorf("%v: dsh told contextWindow %d, maxTokens %d; want %d, %d", c.cx, m.ContextWindow, m.MaxTokens, c.window, c.limit)
		}
		lines := strings.Join(dshProviderLines("high", magpieModels("dsh"), gateway.URL()), "\n") + "\n"
		if !strings.Contains(lines, "contextWindow: "+strconv.Itoa(c.window)+"\n") {
			t.Errorf("%v: llm-deepseek entry, want contextWindow: %d:\n%s", c.cx, c.window, lines)
		}
	}
}

// dsh's own models are the ones dsh ships, named as dsh names them
// (@deepseek-ai/dsh-llm-deepseek's DEFAULT_MODELS, 0.2.1 on):
// deepseek-flash is DeepSeek-V4.1-Flash, and deepseek-v4-flash, gone from
// dsh since 0.1.6, isn't offered (Kylin_Cloud on X). A profile that still
// starts on it is read as it is and not rewritten.
func TestDshOwnModelsAreDshs(t *testing.T) {
	home := dshTempHome(t)
	saveDeepseek(t)
	dir := filepath.Join(home, ".dsh")
	web := filepath.Join(dir, "profiles", "web", "cordis.patch.yml")
	os.MkdirAll(filepath.Dir(web), 0o755)
	os.WriteFile(web, []byte("# Your patch layer for this dsh profile.\n[]\n"), 0o644)
	settings := filepath.Join(dir, "settings.yaml")
	saved := "agent-default-model:\n  provider: deepseek-official\n  model: deepseek-v4-flash\n"
	os.WriteFile(settings, []byte(saved), 0o644)

	want := map[string]string{"deepseek-flash": "DeepSeek-V4.1-Flash", "deepseek-v4-pro": "DeepSeek-V4-Pro"}
	own := func(name string, opts []Option) {
		t.Helper()
		got := map[string]string{}
		for _, o := range opts {
			if !strings.HasPrefix(o.Value, magpieID+"/") {
				got[o.Value] = o.Label
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: dsh's own models %v, want %v", name, got, want)
		}
		for v, l := range want {
			if got[v] != l {
				t.Fatalf("%s: %s is %q, want %q (all: %v)", name, v, got[v], l, got)
			}
		}
	}

	f := dsh(home).Field("model")
	own("dsh", f.Options(nil))
	if f.Get() != "deepseek-v4-flash" {
		t.Fatalf("the saved start: %q", f.Get())
	}
	if b, _ := os.ReadFile(settings); string(b) != saved {
		t.Fatalf("the saved start was rewritten:\n%s", b)
	}

	// a stopped distro's dsh lists the same
	d := distro{Name: "Stopped", Root: t.TempDir(), Home: "/home/me", Gateway: "172.20.0.1"}
	k := wslKindOf("dsh")
	own("dsh in a stopped distro", asleep(wslAgent(k, d), k, d).Field("model").Options(nil))
}

// Yetone/magpie#12033 (Part 1): recreating ~/.dsh/settings.yaml when
// deepseek-acp is absent (or after DSH 0.4.0 migrated it to
// settings.yaml.imported) triggers DSH's legacy importer on every boot and
// causes a cordis.patch.yml rewrite loop.
func TestDshSettingsNotRecreatedAfterImportWithoutACP(t *testing.T) {
	home := dshTempHome(t)
	if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".dsh")
	t.Setenv("DSH_HOME", dir)
	desktop := filepath.Join(dir, "profiles", "desktop", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(desktop), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(desktop, []byte(dshProfileTemplate), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, "settings.yaml")
	imported := settings + ".imported"
	if err := os.WriteFile(imported, []byte("llm-deepseek:\n  thinking: enabled\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := dsh(home)
	if err := a.Field("model").Set("magpie/deepseek/pro"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		b, _ := os.ReadFile(settings)
		t.Fatalf("Set recreated settings.yaml when settings.yaml.imported exists and deepseek-acp is absent:\n%s", b)
	}
	if err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		b, _ := os.ReadFile(settings)
		t.Fatalf("Sync recreated settings.yaml when settings.yaml.imported exists and deepseek-acp is absent:\n%s", b)
	}
	if trouble := dshWiredOnce(); trouble != "" {
		t.Fatal(trouble)
	}
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		b, _ := os.ReadFile(settings)
		t.Fatalf("dshWiredOnce recreated settings.yaml when settings.yaml.imported exists and deepseek-acp is absent:\n%s", b)
	}
}

// Yetone/magpie#12033 (Part 2): writing <profile>/cordis.patch.yml must
// coordinate on <profile>/package.json.lock so magpie waits for an active
// DSH/dshmarket writer and reads the updated patch file inside the lock
// instead of clobbering concurrent changes.
func TestDshProfileLockWaitsAndPreservesConcurrentEdits(t *testing.T) {
	home := dshTempHome(t)
	dir := filepath.Join(home, ".dsh")
	profileDir := filepath.Join(dir, "profiles", "web")
	patch := filepath.Join(profileDir, "cordis.patch.yml")
	lockPath := filepath.Join(profileDir, "package.json.lock")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initial := "# Your patch layer for this dsh profile.\n- id: existing\n  config:\n    a: 1\n"
	if err := os.WriteFile(patch, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate an active DSH / dshmarket process holding package.json.lock.
	if err := os.WriteFile(lockPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- dshChange(here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
			items = append(items, dshItem{
				id:    "magpie-entry",
				lines: []string{"- id: magpie-entry", "  config:", "    from: magpie"},
			})
			return items, true, nil
		})
	}()
	<-started

	// Give dshChange time to attempt writing while the lock is held.
	select {
	case err := <-done:
		t.Fatalf("dshChange returned while package.json.lock was held by an active process (err=%v)", err)
	case <-time.After(120 * time.Millisecond):
	}

	// While still holding package.json.lock, simulate DSH/dshmarket saving
	// an entry to cordis.patch.yml, then release the lock.
	concurrent := initial + "- id: dshmarket-plugin\n  config:\n    enabled: true\n"
	if err := os.WriteFile(patch, []byte(concurrent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dshChange failed after lock release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dshChange did not finish after package.json.lock was released")
	}

	got, err := os.ReadFile(patch)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	for _, want := range []string{"- id: existing", "- id: dshmarket-plugin", "- id: magpie-entry"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q after coordinated write:\n%s", want, s)
		}
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("package.json.lock was left behind: %v", err)
	}
}

// Legitimate deepseek-acp users (with deepseek-acp on PATH, or with an
// existing settings.yaml on disk) still get settings.yaml maintained,
// while fresh DSH 0.4.0 homes without deepseek-acp never get a spurious
// settings.yaml created.
func TestDshSettingsWrittenWhenACPInstalled(t *testing.T) {
	t.Run("fresh home without deepseek-acp creates no settings.yaml", func(t *testing.T) {
		home := dshTempHome(t)
		if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home, ".dsh")
		t.Setenv("DSH_HOME", dir)
		desktop := filepath.Join(dir, "profiles", "desktop", "cordis.patch.yml")
		if err := os.MkdirAll(filepath.Dir(desktop), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(desktop, []byte(dshProfileTemplate), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := dsh(home).Field("model").Set("magpie/deepseek/pro"); err != nil {
			t.Fatal(err)
		}
		if trouble := dshWiredOnce(); trouble != "" {
			t.Fatal(trouble)
		}
		if _, err := os.Stat(filepath.Join(dir, "settings.yaml")); !os.IsNotExist(err) {
			t.Fatalf("settings.yaml created without deepseek-acp: %v", err)
		}
	})

	t.Run("deepseek-acp binary on PATH writes settings.yaml", func(t *testing.T) {
		home := dshTempHome(t)
		if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		binName := "deepseek-acp"
		if runtime.GOOS == "windows" {
			binName += ".exe"
			t.Setenv("PATHEXT", ".EXE;.CMD")
		}
		testenv.Program(t, filepath.Join(binDir, binName), "#!/bin/sh\n")
		t.Setenv("PATH", binDir)
		prev := dshACPInstalled
		dshACPInstalled = realDshACPInstalled
		t.Cleanup(func() { dshACPInstalled = prev })

		dir := filepath.Join(home, ".dsh")
		t.Setenv("DSH_HOME", dir)
		web := filepath.Join(dir, "profiles", "web", "cordis.patch.yml")
		if err := os.MkdirAll(filepath.Dir(web), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(web, []byte(dshProfileTemplate), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := dsh(home).Field("model").Set("magpie/deepseek/pro"); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "settings.yaml"))
		if err != nil {
			t.Fatalf("settings.yaml not written with deepseek-acp on PATH: %v", err)
		}
		if !strings.Contains(string(b), "llm-pi-ai:\n  providers:\n    magpie:\n") {
			t.Fatalf("settings.yaml missing magpie route:\n%s", b)
		}
	})

	t.Run("existing settings.yaml is updated even without deepseek-acp on PATH", func(t *testing.T) {
		home := dshTempHome(t)
		if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: "k", Models: []string{"pro", "flash"}}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home, ".dsh")
		t.Setenv("DSH_HOME", dir)
		web := filepath.Join(dir, "profiles", "web", "cordis.patch.yml")
		if err := os.MkdirAll(filepath.Dir(web), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(web, []byte(dshProfileTemplate), 0o644); err != nil {
			t.Fatal(err)
		}
		settings := filepath.Join(dir, "settings.yaml")
		if err := os.WriteFile(settings, []byte("ui:\n  theme: dark\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		a := dsh(home)
		if err := a.Field("model").Set("magpie/deepseek/pro"); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(settings)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "theme: dark") || !strings.Contains(string(b), "    magpie:\n") {
			t.Fatalf("existing settings.yaml not updated:\n%s", b)
		}
		// Once DSH renames settings.yaml -> settings.yaml.imported, magpie does not recreate it.
		if err := os.Rename(settings, settings+".imported"); err != nil {
			t.Fatal(err)
		}
		if trouble := dshWiredOnce(); trouble != "" {
			t.Fatal(trouble)
		}
		if _, err := os.Stat(settings); !os.IsNotExist(err) {
			t.Fatalf("settings.yaml recreated after DSH imported it: %v", err)
		}
	})
}

func TestDshProfileLockStaleRecovery(t *testing.T) {
	setup := func(t *testing.T) (home, patch, lockPath string) {
		t.Helper()
		home = dshTempHome(t)
		profileDir := filepath.Join(home, ".dsh", "profiles", "web")
		patch = filepath.Join(profileDir, "cordis.patch.yml")
		lockPath = filepath.Join(profileDir, "package.json.lock")
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(patch, []byte("# mine\n[]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		prevBackoff := dshLockBackoffStart
		dshLockBackoffStart = 2 * time.Millisecond
		t.Cleanup(func() { dshLockBackoffStart = prevBackoff })
		return home, patch, lockPath
	}

	writeEntry := func(t *testing.T, home, patch string) error {
		t.Helper()
		return dshChange(here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
			return append(items, dshItem{id: "ok", lines: []string{"- id: ok"}}), true, nil
		})
	}

	t.Run("dead plain PID recovered promptly", func(t *testing.T) {
		home, patch, lockPath := setup(t)
		prevAlive := dshLockPIDAlive
		dshLockPIDAlive = func(pid int) (bool, bool) { return pid == os.Getpid(), true }
		t.Cleanup(func() { dshLockPIDAlive = prevAlive })

		if err := os.WriteFile(lockPath, []byte("999999"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeEntry(t, home, patch); err != nil {
			t.Fatalf("dead PID lock not recovered: %v", err)
		}
		if b, _ := os.ReadFile(patch); !strings.Contains(string(b), "- id: ok") {
			t.Fatalf("patch not updated:\n%s", b)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("lock file leaked: %v", err)
		}
		if _, err := os.Stat(lockPath + ".reap"); !os.IsNotExist(err) {
			t.Fatalf("reap guard leaked: %v", err)
		}
	})

	t.Run("dead JSON PID recovered promptly", func(t *testing.T) {
		home, patch, lockPath := setup(t)
		prevAlive := dshLockPIDAlive
		dshLockPIDAlive = func(pid int) (bool, bool) { return pid == os.Getpid(), true }
		t.Cleanup(func() { dshLockPIDAlive = prevAlive })

		if err := os.WriteFile(lockPath, []byte(`{"pid":999998,"at":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeEntry(t, home, patch); err != nil {
			t.Fatalf("dead JSON PID lock not recovered: %v", err)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("lock file leaked: %v", err)
		}
	})

	t.Run("fresh empty lock is waited on rather than deleted", func(t *testing.T) {
		home, patch, lockPath := setup(t)
		prevWait, prevStale := dshLockWait, dshLockStale
		dshLockWait = 80 * time.Millisecond
		dshLockStale = 30 * time.Second
		t.Cleanup(func() { dshLockWait, dshLockStale = prevWait, prevStale })

		// Simulate a writer that just created package.json.lock with O_EXCL
		// and has not written its PID yet.
		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeEntry(t, home, patch); err == nil {
			t.Fatal("fresh empty lock was prematurely deleted")
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("fresh empty lock was removed: %v", err)
		}
	})

	t.Run("old empty and corrupt locks recovered cleanly", func(t *testing.T) {
		for _, content := range []string{"", "not-a-pid", "-5", "0", "{bad json"} {
			home, patch, lockPath := setup(t)
			if err := os.WriteFile(lockPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-2 * dshLockStale)
			if err := os.Chtimes(lockPath, old, old); err != nil {
				t.Fatal(err)
			}
			if err := writeEntry(t, home, patch); err != nil {
				t.Fatalf("old lock %q not recovered: %v", content, err)
			}
			if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
				t.Fatalf("old lock %q leaked: %v", content, err)
			}
		}
	})

	t.Run("live PID with old mtime is never deleted", func(t *testing.T) {
		home, patch, lockPath := setup(t)
		prevWait := dshLockWait
		dshLockWait = 80 * time.Millisecond
		t.Cleanup(func() { dshLockWait = prevWait })

		liveBody := strconv.Itoa(os.Getpid())
		if err := os.WriteFile(lockPath, []byte(liveBody), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-10 * dshLockStale)
		if err := os.Chtimes(lockPath, old, old); err != nil {
			t.Fatal(err)
		}
		if err := writeEntry(t, home, patch); err == nil {
			t.Fatal("live PID lock with old mtime was stolen")
		}
		got, err := os.ReadFile(lockPath)
		if err != nil || string(got) != liveBody {
			t.Fatalf("live lock was modified or removed: err=%v body=%q", err, got)
		}
		if b, _ := os.ReadFile(patch); string(b) != "# mine\n[]\n" {
			t.Fatalf("patch modified despite lock timeout:\n%s", b)
		}
	})

	t.Run("unreadable lock waits while fresh and recovers once stale", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not prevent reads on Windows or as root")
		}
		home, patch, lockPath := setup(t)
		prevWait, prevStale := dshLockWait, dshLockStale
		dshLockWait = 60 * time.Millisecond
		dshLockStale = 30 * time.Second
		t.Cleanup(func() { dshLockWait, dshLockStale = prevWait, prevStale })

		if err := os.WriteFile(lockPath, []byte("999999"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })
		if err := writeEntry(t, home, patch); err == nil {
			t.Fatal("fresh unreadable lock was prematurely removed")
		}
		old := time.Now().Add(-2 * dshLockStale)
		if err := os.Chtimes(lockPath, old, old); err != nil {
			t.Fatal(err)
		}
		if err := writeEntry(t, home, patch); err != nil {
			t.Fatalf("stale unreadable lock was not recovered: %v", err)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("lock file leaked after stale unreadable recovery: %v", err)
		}
	})
}

func TestDshProfileLockTimeoutAndCancelLeaveLiveLockAndPatchIntact(t *testing.T) {
	home := dshTempHome(t)
	profileDir := filepath.Join(home, ".dsh", "profiles", "web")
	patch := filepath.Join(profileDir, "cordis.patch.yml")
	lockPath := filepath.Join(profileDir, "package.json.lock")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := "# mine\n- id: keep\n  config:\n    v: 1\n"
	if err := os.WriteFile(patch, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	liveBody := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(lockPath, []byte(liveBody), 0o600); err != nil {
		t.Fatal(err)
	}
	liveStat, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	prevWait, prevBackoff := dshLockWait, dshLockBackoffStart
	dshLockWait = 60 * time.Millisecond
	dshLockBackoffStart = 5 * time.Millisecond
	t.Cleanup(func() { dshLockWait, dshLockBackoffStart = prevWait, prevBackoff })

	// Timeout case
	if err := dshChange(here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
		t.Error("change callback ran without holding the lock")
		return items, true, nil
	}); err == nil {
		t.Fatal("expected timeout error while live lock held")
	}

	// Context cancellation case
	dshLockWait = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := dshChangeContext(ctx, here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
		t.Error("change callback ran after context cancellation")
		return items, true, nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context.DeadlineExceeded", err)
	}

	// Verify live holder's lock and cordis.patch.yml are completely untouched.
	curStat, err := os.Lstat(lockPath)
	if err != nil || !os.SameFile(liveStat, curStat) {
		t.Fatalf("live lock was removed or replaced: err=%v", err)
	}
	if b, _ := os.ReadFile(patch); string(b) != orig {
		t.Fatalf("cordis.patch.yml corrupted:\n%s", b)
	}

	// Release live lock, then confirm an error inside change cleans up our lock.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	if err := dshChange(here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
		return nil, false, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock leaked after callback error: %v", err)
	}
}

func TestDshProfileLockConcurrentContention(t *testing.T) {
	home := dshTempHome(t)
	profileDir := filepath.Join(home, ".dsh", "profiles", "web")
	patch := filepath.Join(profileDir, "cordis.patch.yml")
	lockPath := filepath.Join(profileDir, "package.json.lock")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patch, []byte("# concurrent\n[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prevBackoff := dshLockBackoffStart
	dshLockBackoffStart = 2 * time.Millisecond
	t.Cleanup(func() { dshLockBackoffStart = prevBackoff })

	const (
		magpieWorkers   = 4
		externalWorkers = 4
		writesPerWorker = 5
	)

	var wg sync.WaitGroup
	errs := make(chan error, (magpieWorkers+externalWorkers)*writesPerWorker)

	// Magpie writers using dshChange
	for w := range magpieWorkers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range writesPerWorker {
				id := fmt.Sprintf("magpie-%d-%d", w, i)
				if err := dshChange(here(home), patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
					items = append(items, dshItem{id: id, lines: []string{"- id: " + id}})
					return items, true, nil
				}); err != nil {
					errs <- fmt.Errorf("magpie worker %s: %w", id, err)
					return
				}
			}
		}(w)
	}

	// External DSH/dshmarket writers using the same package.json.lock protocol
	for w := range externalWorkers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range writesPerWorker {
				id := fmt.Sprintf("dsh-%d-%d", w, i)
				unlock, err := dshLockProfile(context.Background(), lockPath, true)
				if err != nil {
					errs <- fmt.Errorf("external lock %s: %w", id, err)
					return
				}
				head, items, rerr := dshRead(patch)
				if rerr == nil {
					items = append(items, dshItem{id: id, lines: []string{"- id: " + id}})
					rerr = dshWrite(patch, head, items)
				}
				unlock()
				if rerr != nil {
					errs <- fmt.Errorf("external write %s: %w", id, rerr)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	b, err := os.ReadFile(patch)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for w := range magpieWorkers {
		for i := range writesPerWorker {
			want := fmt.Sprintf("- id: magpie-%d-%d", w, i)
			if !strings.Contains(s, want) {
				t.Errorf("lost update: missing %q in:\n%s", want, s)
			}
		}
	}
	for w := range externalWorkers {
		for i := range writesPerWorker {
			want := fmt.Sprintf("- id: dsh-%d-%d", w, i)
			if !strings.Contains(s, want) {
				t.Errorf("lost update: missing %q in:\n%s", want, s)
			}
		}
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("package.json.lock left behind: %v", err)
	}
	if _, err := os.Stat(lockPath + ".reap"); !os.IsNotExist(err) {
		t.Fatalf("reap guard left behind: %v", err)
	}
}

// Audit P1-2: a WSL DSH profile lives in the Linux guest's PID namespace,
// so Windows magpie must never probe the host OS PID table with a Linux PID
// written into package.json.lock; a fresh lock with a PID unknown on the
// host must wait rather than be reaped immediately.
func TestDshProfileLockWSLDoesNotProbeHostPID(t *testing.T) {
	home := dshTempHome(t)
	profileDir := filepath.Join(home, ".dsh", "profiles", "web")
	patch := filepath.Join(profileDir, "cordis.patch.yml")
	lockPath := filepath.Join(profileDir, "package.json.lock")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := "# wsl\n[]\n"
	if err := os.WriteFile(patch, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	// Fresh lock containing a Linux guest PID that does not exist on the host.
	if err := os.WriteFile(lockPath, []byte("999999"), 0o600); err != nil {
		t.Fatal(err)
	}

	probed := false
	prevAlive, prevWait, prevBackoff := dshLockPIDAlive, dshLockWait, dshLockBackoffStart
	dshLockPIDAlive = func(pid int) (bool, bool) {
		probed = true
		return false, true
	}
	dshLockWait = 60 * time.Millisecond
	dshLockBackoffStart = 5 * time.Millisecond
	t.Cleanup(func() {
		dshLockPIDAlive, dshLockWait, dshLockBackoffStart = prevAlive, prevWait, prevBackoff
	})

	wslPlace := place{
		home:  home,
		wsl:   &distro{Name: "Ubuntu"},
		spell: func(p string) string { return p },
	}
	err := dshChange(wslPlace, patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
		return append(items, dshItem{id: "wsl-entry", lines: []string{"- id: wsl-entry"}}), true, nil
	})
	if err == nil {
		t.Fatal("WSL dshChange reaped a fresh Linux-PID lock instead of waiting")
	}
	if probed {
		t.Fatal("WSL dshChange probed the host OS PID table with a guest PID")
	}
	if b, _ := os.ReadFile(lockPath); string(b) != "999999" {
		t.Fatalf("fresh WSL lock was modified or removed: %q", b)
	}
	if b, _ := os.ReadFile(patch); string(b) != orig {
		t.Fatalf("patch was modified despite active WSL lock:\n%s", b)
	}

	// Once the WSL lock's mtime ages past dshLockStale, it is recovered safely by mtime.
	old := time.Now().Add(-2 * dshLockStale)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := dshChange(wslPlace, patch, func(_ place, items []dshItem) ([]dshItem, bool, error) {
		return append(items, dshItem{id: "wsl-entry", lines: []string{"- id: wsl-entry"}}), true, nil
	}); err != nil {
		t.Fatalf("stale WSL lock was not recovered by mtime: %v", err)
	}
	if probed {
		t.Fatal("WSL mtime recovery probed the host OS PID table")
	}
	if b, _ := os.ReadFile(patch); !strings.Contains(string(b), "- id: wsl-entry") {
		t.Fatalf("patch missing entry after stale WSL lock recovery:\n%s", b)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock leaked after WSL recovery: %v", err)
	}
}

// Audit P1-1: dshReapStaleLock must re-check mtime equality and
// unconditionally re-evaluate dshIsLockStale before removing path, so a
// lock whose mtime/content became fresh (e.g. replaced on Windows or
// refreshed in place while empty) is never deleted.
func TestDshProfileLockReapRevalidatesStaleness(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "package.json.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * dshLockStale)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	staleFI, _, _, notExist, isDir := dshReadLockInfo(lockPath)
	if notExist || isDir || staleFI == nil {
		t.Fatalf("dshReadLockInfo failed: notExist=%v isDir=%v fi=%v", notExist, isDir, staleFI)
	}
	// Refresh mtime to now (same empty content, now fresh — not stale).
	now := time.Now()
	if err := os.Chtimes(lockPath, now, now); err != nil {
		t.Fatal(err)
	}
	if dshReapStaleLock(lockPath, staleFI, true) {
		t.Fatal("dshReapStaleLock deleted a freshly updated empty lock")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("fresh lock was deleted: %v", err)
	}

	// Replace the file entirely with a fresh live-PID lock: must not be deleted.
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	staleFI, _, _, notExist, isDir = dshReadLockInfo(lockPath)
	if notExist || isDir || staleFI == nil {
		t.Fatalf("dshReadLockInfo failed: notExist=%v isDir=%v fi=%v", notExist, isDir, staleFI)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	liveBody := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(lockPath, []byte(liveBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if dshReapStaleLock(lockPath, staleFI, true) {
		t.Fatal("dshReapStaleLock deleted a newly replaced live lock")
	}
	if got, err := os.ReadFile(lockPath); err != nil || string(got) != liveBody {
		t.Fatalf("newly replaced live lock altered: err=%v got=%q", err, got)
	}
}
