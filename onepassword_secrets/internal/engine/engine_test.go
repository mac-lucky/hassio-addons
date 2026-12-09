package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/connectd"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/discover"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/ha"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/opconnect"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/options"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/render"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/secret"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/state"
)

// Sentinel values: they may appear in the rendered secrets files and
// nowhere else.
const (
	sFan    = "SENTINEL-fan-token-1"
	sFan2   = "SENTINEL-fan-token-2"
	sMQTT   = "SENTINEL-mqtt-pass"
	sNode   = "SENTINEL-node-api-key"
	sGitTok = "SENTINEL-git-token"
	sNotif  = "SENTINEL-notify-key"
)

var sentinels = []string{sFan, sFan2, sMQTT, sNode, sGitTok, sNotif}

// fakeConnect serves one vault whose items the test edits.
type fakeConnect struct {
	mu      sync.Mutex
	items   map[string]opconnect.Item
	healthy bool
	down    bool
	fetches int
	// needsKick is a real Connect's fresh start: not synced until a
	// request with a token arrives.
	needsKick bool
}

func newFakeConnect() *fakeConnect {
	return &fakeConnect{healthy: true, items: map[string]opconnect.Item{}}
}

func (f *fakeConnect) set(id, title string, version int, fields map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := opconnect.Item{ID: id, Title: title, Version: version, VaultID: "vault1", UpdatedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)}
	for label, value := range fields {
		typ := "CONCEALED"
		if label == "rotated_at" || label == "interval" || label == "rotation" {
			typ = "STRING"
		}
		item.Fields = append(item.Fields, opconnect.Field{ID: label, Label: label, Type: typ, Value: secret.New(value)})
	}
	f.items[id] = item
}

func (f *fakeConnect) Health(context.Context) (opconnect.Health, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return opconnect.Health{}, errors.New("dial tcp 127.0.0.1:8080: connect: connection refused")
	}
	status := "AVAILABLE"
	if !f.healthy || f.needsKick {
		status = "NOT_SYNCED"
	}
	return opconnect.Health{Version: "1.8.3", Dependencies: []opconnect.Dependency{{Service: "account_data", Status: status}}}, nil
}

func (f *fakeConnect) Vaults(context.Context) ([]opconnect.Vault, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.needsKick {
		f.needsKick = false
		return nil, &opconnect.StatusError{Code: 503, Message: "not synced"}
	}
	return []opconnect.Vault{{ID: "vault1", Name: "homeassistant"}}, nil
}

func (f *fakeConnect) Items(_ context.Context, vaultID string) ([]opconnect.ItemSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []opconnect.ItemSummary
	for _, it := range f.items {
		s := opconnect.ItemSummary{ID: it.ID, Title: it.Title, Version: it.Version}
		s.Vault.ID = vaultID
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeConnect) Item(_ context.Context, _, itemID string) (opconnect.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	return f.items[itemID], nil
}

// fakeHA records every call, with its payload serialized.
type fakeHA struct {
	mu          sync.Mutex
	calls       []string
	payloads    []string
	checkOK     bool
	services    map[string]map[string]bool
	healthyBack bool
	up          bool
	addons      []ha.Addon
	options     map[string]map[string]any
	// restartErr is what RestartCore returns; coreRestarted makes HasState
	// report the pushed sensor gone (a restart from elsewhere).
	restartErr    error
	coreRestarted bool
	checkReason   string
	// checkErr is CheckConfig with no verdict: Core down or not answering.
	checkErr error
	// onWaitHealthy runs inside WaitHealthy (a stop mid-restart, say).
	onWaitHealthy func()
	// optionsErr is AddonOptions' error per slug.
	optionsErr map[string]error
	// stateErr is what SetState returns: Core does not take the pushed
	// sensor while it is down.
	stateErr error
}

func newFakeHA() *fakeHA {
	return &fakeHA{
		checkOK:     true,
		healthyBack: true,
		up:          true,
		services: map[string]map[string]bool{
			"template":                {"reload": true},
			"persistent_notification": {"create": true},
		},
		addons: []ha.Addon{
			{Slug: "core_mosquitto", Name: "Mosquitto broker", State: "started"},
			{Slug: "45df7312_zigbee2mqtt", Name: "Zigbee2MQTT", State: "started"},
			{Slug: "self_slug", Name: "1Password Secrets", State: "started"},
		},
		options: map[string]map[string]any{
			"core_mosquitto":       {"logins": []any{map[string]any{"username": "z2m", "password": "!secret mqtt_password"}}},
			"45df7312_zigbee2mqtt": {},
			"self_slug":            {"connect_token": "!secret should_be_ignored"},
		},
	}
}

func (h *fakeHA) rec(call string, payload any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, call)
	b, _ := json.Marshal(payload)
	h.payloads = append(h.payloads, string(b))
}

func (h *fakeHA) callList() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.calls, "\n")
}

func (h *fakeHA) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = nil
}

func (h *fakeHA) CheckConfig(context.Context) (bool, string, error) {
	h.rec("check_config", nil)
	if h.checkErr != nil {
		return false, "", h.checkErr
	}
	if h.checkOK {
		return true, "", nil
	}
	if h.checkReason != "" {
		return false, h.checkReason, nil
	}
	return false, "Invalid config for 'xiaomi_miio' at configuration.yaml, line 2: got 'x'", nil
}

func (h *fakeHA) Services(context.Context) (map[string]map[string]bool, error) {
	h.rec("services", nil)
	return h.services, nil
}

func (h *fakeHA) CallService(_ context.Context, domain, service string, data map[string]any) error {
	h.rec("service "+domain+"."+service, data)
	return nil
}

func (h *fakeHA) Probe(context.Context) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	up := h.up
	// After a restart Core is down for one probe.
	h.up = true
	return up
}

func (h *fakeHA) WaitHealthy(context.Context, time.Duration) bool {
	h.rec("wait_healthy", nil)
	if h.onWaitHealthy != nil {
		h.onWaitHealthy()
	}
	return h.healthyBack
}

func (h *fakeHA) RestartCore(context.Context) error {
	h.rec("restart_core", nil)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.restartErr != nil {
		return h.restartErr
	}
	h.up = false
	return nil
}

func (h *fakeHA) FireEvent(_ context.Context, eventType string, data map[string]any) error {
	h.rec("event "+eventType, data)
	return nil
}

func (h *fakeHA) SetState(_ context.Context, entityID, st string, attrs map[string]any) error {
	h.rec("state "+entityID+"="+st, attrs)
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stateErr
}

func (h *fakeHA) HasState(_ context.Context, entityID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.coreRestarted, nil
}

func (h *fakeHA) Notify(_ context.Context, id, title, message string) error {
	h.rec("notify "+id, map[string]string{"title": title, "message": message})
	return nil
}

func (h *fakeHA) Dismiss(_ context.Context, id string) error {
	h.rec("dismiss "+id, nil)
	return nil
}

func (h *fakeHA) Addons(context.Context) ([]ha.Addon, error) {
	h.rec("addons", nil)
	return h.addons, nil
}

func (h *fakeHA) AddonOptions(_ context.Context, slug string) (map[string]any, error) {
	h.rec("addon_options "+slug, nil)
	if err := h.optionsErr[slug]; err != nil {
		return nil, err
	}
	return h.options[slug], nil
}

func (h *fakeHA) RestartAddon(_ context.Context, slug string) error {
	h.rec("restart_addon "+slug, nil)
	return nil
}

type harness struct {
	t       *testing.T
	root    string
	data    string
	connect *fakeConnect
	ha      *fakeHA
	engine  *Engine
	logs    *bytes.Buffer
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T, mutate func(*options.Options)) *harness {
	t.Helper()
	root := t.TempDir()
	data := t.TempDir()
	write(t, root, "configuration.yaml", `xiaomi_miio:
  token: !secret xiaomi_fan_token
template: !include templates.yaml
notify:
  - platform: x
    api_key: !secret notify_key
`)
	write(t, root, "templates.yaml", "- sensor:\n    - name: t\n      state: !secret xiaomi_fan_token\n")
	write(t, root, "esphome/node.yaml", "api:\n  encryption:\n    key: !secret node_api_key\n")
	write(t, root, "esphome/secrets.yaml", "node_api_key: "+sNode+"\nwifi_ssid: home\n")
	write(t, root, "zigbee2mqtt/configuration.yaml", "mqtt:\n  password: '!secret mqtt_password'\n")
	write(t, root, "secrets.yaml", "# existing comment\nxiaomi_fan_token: "+sFan+"\nhand_written: keep-me\nmqtt_password: "+sMQTT+"\nnotify_key: "+sNotif+"\n")

	opts := options.Defaults()
	opts.ConnectToken = "tok"
	// As main leaves them: the bytes wiped, the flag kept.
	opts.CredentialsSet = true
	opts.SecretsFiles = []string{"secrets.yaml", "esphome/secrets.yaml", "zigbee2mqtt/secret.yaml"}
	if mutate != nil {
		mutate(&opts)
	}

	conn := newFakeConnect()
	conn.set("i1", "homeassistant fan", 1, map[string]string{"xiaomi_fan_token": sFan, "rotated_at": "2025-01-01", "interval": "365d", "rotation": "r3-manual"})
	conn.set("i2", "homeassistant mqtt", 1, map[string]string{"mqtt_password": sMQTT})
	conn.set("i3", "esphome node", 1, map[string]string{"node_api_key": sNode})
	conn.set("i4", "homeassistant gitops", 1, map[string]string{"gitops_git_token": sGitTok})
	conn.set("i5", "homeassistant notify", 1, map[string]string{"notify_key": sNotif})

	logs := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	fha := newFakeHA()
	e, err := New(Config{
		Options:                opts,
		Version:                "test",
		SelfSlug:               "self_slug",
		Root:                   root,
		StatePath:              filepath.Join(data, "state.json"),
		KeyPath:                filepath.Join(data, "fingerprint.key"),
		ActivityPath:           filepath.Join(data, "activity.jsonl"),
		PreviousDir:            filepath.Join(data, "previous"),
		SupervisorSecretsDelay: time.Millisecond,
		RestartDownTimeout:     time.Second,
		RestartUpTimeout:       time.Second,
	}, conn, fha, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, root: root, data: data, connect: conn, ha: fha, engine: e, logs: logs}
}

func (h *harness) read(rel string) map[string]any {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, filepath.FromSlash(rel)))
	if err != nil {
		h.t.Fatalf("reading %s: %v", rel, err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		h.t.Fatalf("%s: %v", rel, err)
	}
	return m
}

func (h *harness) sync() Status {
	h.engine.SyncOnce(context.Background())
	return h.engine.Status()
}

// assertNoLeak checks every place a value must never reach.
func (h *harness) assertNoLeak() {
	h.t.Helper()
	st := h.engine.Status()
	statusJSON, _ := json.Marshal(st)
	places := map[string]string{
		"status":        string(statusJSON),
		"status %+v":    fmt.Sprintf("%+v", st),
		"logs":          h.logs.String(),
		"ha calls":      h.ha.callList() + strings.Join(h.ha.payloads, "\n"),
		"history":       fmt.Sprintf("%+v", h.engine.History(1000)),
		"state.json":    readOr(filepath.Join(h.data, "state.json")),
		"activity file": readOr(filepath.Join(h.data, "activity.jsonl")),
	}
	for name, text := range places {
		for _, s := range sentinels {
			if strings.Contains(text, s) {
				h.t.Fatalf("value %s leaked into %s", s, name)
			}
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(h.data, "previous")); len(entries) != 0 {
		h.t.Fatalf("plaintext previous copies left behind: %v", entries)
	}
}

func readOr(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestAdoptThenRotate(t *testing.T) {
	h := newHarness(t, nil)
	st := h.sync()

	root := h.read("secrets.yaml")
	if root["xiaomi_fan_token"] != sFan || root["hand_written"] != "keep-me" || root["mqtt_password"] != sMQTT || root["gitops_git_token"] != sGitTok {
		t.Fatalf("root file = %v", root)
	}
	esp := h.read("esphome/secrets.yaml")
	if esp["node_api_key"] != sNode || esp["wifi_ssid"] != "home" || esp["mqtt_password"] != nil {
		t.Fatalf("esphome file = %v", esp)
	}
	z2m := h.read("zigbee2mqtt/secret.yaml")
	if len(z2m) != 1 || z2m["mqtt_password"] != sMQTT {
		t.Fatalf("zigbee2mqtt file = %v", z2m)
	}
	if !strings.Contains(readOr(filepath.Join(h.root, "secrets.yaml")), "# existing comment") {
		t.Fatal("comment lost")
	}
	if st.State != StateHealthy && st.State != StateAttention {
		t.Fatalf("state = %s %s %+v", st.State, st.Headline, st.Problems)
	}
	// Adoption: values that did not change trigger no reload or restart.
	// Only Z2M, whose secret.yaml did not exist, is restarted.
	calls := h.ha.callList()
	for _, unwanted := range []string{"restart_core", "service template.reload", "restart_addon core_mosquitto", "notify onepassword_secrets_devices"} {
		if strings.Contains(calls, unwanted) {
			t.Fatalf("adoption refreshed unchanged values (%s):\n%s", unwanted, calls)
		}
	}
	if !strings.Contains(calls, "restart_addon 45df7312_zigbee2mqtt") {
		t.Fatalf("Z2M not restarted for its new file:\n%s", calls)
	}
	rows := map[string]SecretRow{}
	for _, r := range st.Secrets {
		rows[r.Key] = r
	}
	if rows["hand_written"].State != RowUnmanaged || rows["xiaomi_fan_token"].State != RowSynced || !rows["xiaomi_fan_token"].Overdue {
		t.Fatalf("rows = %+v", rows)
	}
	if got := rows["mqtt_password"].UsedBy; len(got) != 2 {
		t.Fatalf("mqtt_password used by = %+v", got)
	}
	h.assertNoLeak()

	// A second sync with nothing changed fetches nothing and writes nothing.
	h.ha.reset()
	fetches := h.connect.fetches
	before := readOr(filepath.Join(h.root, "secrets.yaml"))
	h.sync()
	if h.connect.fetches != fetches || readOr(filepath.Join(h.root, "secrets.yaml")) != before {
		t.Fatal("an unchanged vault was refetched or rewritten")
	}

	// Rotate the fan token: xiaomi_miio has no reload service -> guarded
	// restart; template reloads.
	h.ha.reset()
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2, "rotated_at": "2026-10-01", "interval": "365d"})
	st = h.sync()
	if h.read("secrets.yaml")["xiaomi_fan_token"] != sFan2 {
		t.Fatal("rotated value not written")
	}
	calls = h.ha.callList()
	for _, want := range []string{"check_config", "service template.reload", "restart_core", "wait_healthy", "event onepassword_secrets_changed"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing %q in calls:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "restart_addon") {
		t.Fatalf("no add-on uses the fan token:\n%s", calls)
	}
	for _, r := range st.Secrets {
		if r.Key == "xiaomi_fan_token" && r.Overdue {
			t.Fatal("rotation metadata not refreshed")
		}
	}
	h.assertNoLeak()

	// Rotate the MQTT password: Mosquitto (option !secret) and Z2M (string
	// ref in its directory) restart; HA does not.
	h.ha.reset()
	h.connect.set("i2", "homeassistant mqtt", 2, map[string]string{"mqtt_password": "SENTINEL-mqtt-pass-2"})
	sentinels = append(sentinels, "SENTINEL-mqtt-pass-2")
	h.sync()
	calls = h.ha.callList()
	if !strings.Contains(calls, "restart_addon core_mosquitto") || !strings.Contains(calls, "restart_addon 45df7312_zigbee2mqtt") || strings.Contains(calls, "restart_core") || strings.Contains(calls, "self_slug") && strings.Contains(calls, "restart_addon self_slug") {
		t.Fatalf("calls:\n%s", calls)
	}
	if h.read("zigbee2mqtt/secret.yaml")["mqtt_password"] != "SENTINEL-mqtt-pass-2" {
		t.Fatal("z2m file not updated")
	}

	// ESPHome key: devices notified, nothing restarted.
	h.ha.reset()
	h.connect.set("i3", "esphome node", 2, map[string]string{"node_api_key": "SENTINEL-node-2"})
	sentinels = append(sentinels, "SENTINEL-node-2")
	h.sync()
	calls = h.ha.callList()
	if !strings.Contains(calls, "notify onepassword_secrets_devices") || strings.Contains(calls, "restart") {
		t.Fatalf("calls:\n%s", calls)
	}
	h.assertNoLeak()
}

// An empty field never wipes a value the file holds, and does not take the
// key over: deleting the field leaves the hand-written value alone. A new
// key is still written empty, for a value left blank on purpose.
func TestEmptyFieldKeepsTheFileValue(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.connect.set("i6", "homeassistant extra", 1, map[string]string{"hand_written": ""})
	st := h.sync()
	if got := h.read("secrets.yaml")["hand_written"]; got != "keep-me" {
		t.Fatalf("hand_written = %#v, want the file's value kept", got)
	}
	if !strings.Contains(fmt.Sprint(st.Problems), "hand_written is empty") {
		t.Fatalf("no empty-value warning: %+v", st.Problems)
	}

	h.connect.set("i6", "homeassistant extra", 2, map[string]string{})
	h.sync()
	if got := h.read("secrets.yaml")["hand_written"]; got != "keep-me" {
		t.Fatalf("hand_written = %#v after the empty field was deleted, want it kept", got)
	}

	h.connect.set("i6", "homeassistant extra", 3, map[string]string{"anon_broker": ""})
	h.sync()
	if got, ok := h.read("secrets.yaml")["anon_broker"]; !ok || got != "" {
		t.Fatalf("anon_broker = %#v (present %v), want written empty", got, ok)
	}
	h.assertNoLeak()
}

// An add-on whose options cannot be read keeps the references it had; one
// never read is asked again next cycle, without switching off pruning.
func TestUnreadableAddonOptionsKeepTheirReferences(t *testing.T) {
	uses := func(h *harness) bool {
		for _, r := range h.engine.addonRefs {
			if r.Slug == "core_mosquitto" {
				return true
			}
		}
		return false
	}
	h := newHarness(t, nil)
	h.ha.optionsErr = map[string]error{"core_mosquitto": errors.New("supervisor said 500")}
	h.sync()
	if !h.engine.addonsLoaded || !h.engine.addonRefsAt.IsZero() || uses(h) {
		t.Fatalf("loaded %v, stamped %v, mosquitto refs %v", h.engine.addonsLoaded, h.engine.addonRefsAt, uses(h))
	}
	h.ha.optionsErr = nil
	h.sync()
	if h.engine.addonRefsAt.IsZero() || !uses(h) {
		t.Fatal("not read again on the next cycle")
	}
	h.ha.optionsErr = map[string]error{"core_mosquitto": errors.New("supervisor said 500")}
	h.engine.addonRefsAt = time.Time{} // the cache expired
	h.sync()
	if !uses(h) || h.engine.addonRefsAt.IsZero() {
		t.Fatalf("previous references dropped: mosquitto refs %v, stamped %v", uses(h), h.engine.addonRefsAt)
	}
}

func TestRestartFailureRollsBackAndHoldsBack(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.ha.healthyBack = false
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	st := h.sync()
	if got := h.read("secrets.yaml")["xiaomi_fan_token"]; got != sFan {
		t.Fatalf("not rolled back: %v", got)
	}
	calls := h.ha.callList()
	if strings.Count(calls, "restart_core") != 2 || !strings.Contains(calls, "notify onepassword_secrets_error") {
		t.Fatalf("calls:\n%s", calls)
	}
	if st.State != StateError {
		t.Fatalf("state = %s", st.State)
	}
	// Same change next poll: held back, not retried.
	h.ha.reset()
	h.ha.healthyBack = true
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") || h.read("secrets.yaml")["xiaomi_fan_token"] != sFan {
		t.Fatalf("held-back change retried:\n%s", h.ha.callList())
	}
	// Sync now clears the hold.
	h.engine.st.HeldBack = ""
	h.sync()
	if h.read("secrets.yaml")["xiaomi_fan_token"] != sFan2 {
		t.Fatal("change not applied after the hold was cleared")
	}
	h.assertNoLeak()
}

func TestCheckConfigFailureRollsBack(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	// An error from Core itself is no "valid": it fails closed.
	h.ha.checkOK, h.ha.checkReason = false, "check_config returned HTTP 500"
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": "SENTINEL-notify-2"})
	sentinels = append(sentinels, "SENTINEL-notify-2")
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif {
		t.Fatalf("not rolled back: %v", got)
	}
	if strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatal("restarted despite a failed check")
	}
	if !strings.HasSuffix(h.engine.st.HeldBackReason, "check_config returned HTTP 500") || h.engine.st.Pending != nil {
		t.Fatalf("held back %q, pending %+v", h.engine.st.HeldBackReason, h.engine.st.Pending)
	}
	h.ha.reset()
	if st := h.sync(); strings.Contains(h.ha.callList(), "check_config") || !strings.Contains(fmt.Sprint(st.Problems), "Update held back") {
		t.Fatalf("held-back change retried: %+v\n%s", st.Problems, h.ha.callList())
	}
	h.assertNoLeak()
}

// A check Core gives no verdict on (down, booting, restarting) keeps the
// new files and retries; only an answered "invalid" rolls back.
func TestCoreDownKeepsChangePending(t *testing.T) {
	for i, down := range []error{errors.New("check_config did not answer"), errors.New("check_config returned HTTP 502")} {
		t.Run(down.Error(), func(t *testing.T) {
			h := newHarness(t, nil)
			h.sync()
			h.ha.checkErr = down
			value := fmt.Sprintf("SENTINEL-notify-down-%d", i)
			sentinels = append(sentinels, value)
			h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
			for range 2 {
				st := h.sync()
				if got := h.read("secrets.yaml")["notify_key"]; got != value {
					t.Fatalf("rolled back while Core was down: %v", got)
				}
				p := h.engine.st.Pending
				if h.engine.st.HeldBack != "" || p == nil || p.Stage != "all" || p.WaitingSince.IsZero() {
					t.Fatalf("held back %q, pending %+v", h.engine.st.HeldBack, p)
				}
				if st.State != StateError || st.Headline != "Waiting for Home Assistant" || strings.Contains(h.ha.callList(), "restart_core") {
					t.Fatalf("status %s %q, calls:\n%s", st.State, st.Headline, h.ha.callList())
				}
			}

			h.ha.checkErr = nil
			h.ha.reset()
			st := h.sync()
			calls := h.ha.callList()
			for _, want := range []string{"check_config", "restart_core", "event onepassword_secrets_changed"} {
				if !strings.Contains(calls, want) {
					t.Fatalf("missing %q once Core answered:\n%s", want, calls)
				}
			}
			if h.engine.st.Pending != nil || st.State == StateError || h.read("secrets.yaml")["notify_key"] != value {
				t.Fatalf("not applied: pending %+v, %s %q", h.engine.st.Pending, st.State, st.Headline)
			}
			for _, a := range h.engine.History(1000) {
				if a.Title == "Finishing an interrupted change" {
					t.Fatal("a wait for Core was logged as an interrupted change")
				}
			}
			h.assertNoLeak()
		})
	}
}

// Core started on a change it did not answer the check for, and the check
// then rejects it: the files are restored and Core is made to drop the
// rejected values (restarted, or a restart asked for in notify mode).
func TestCoreDownThenInvalidRestoresCore(t *testing.T) {
	for _, mode := range []string{"auto", "notify"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(o *options.Options) { o.CoreRestart = mode })
			h.sync()
			h.ha.checkErr = errors.New("check_config returned HTTP 502")
			h.ha.up = false // seen down while the change waits
			value := "SENTINEL-notify-booted-" + mode
			sentinels = append(sentinels, value)
			h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
			h.sync()
			if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown {
				t.Fatalf("Core not marked seen down: %+v", p)
			}
			// Core is back (it restarted, so the pushed sensor is gone) and
			// rejects the new values.
			h.ha.checkErr, h.ha.checkOK, h.ha.coreRestarted = nil, false, true
			h.ha.reset()
			st := h.sync()
			if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.HeldBack == "" {
				t.Fatalf("not rolled back and held: %v, held %q", got, h.engine.st.HeldBack)
			}
			calls := h.ha.callList()
			if mode == "auto" && (!strings.Contains(calls, "restart_core") || !strings.Contains(calls, "wait_healthy")) {
				t.Fatalf("Core not restarted onto the restored files:\n%s", calls)
			}
			if mode == "notify" && (strings.Contains(calls, "restart_core") || len(st.RestartPending) == 0) {
				t.Fatalf("no restart asked for: pending %v, calls:\n%s", st.RestartPending, calls)
			}
			h.assertNoLeak()
		})
	}
}

// A newer value that comes while Core does not answer replaces the waiting
// change: Core starts on the newest values and is refreshed once, and a
// rollback still restores the files from before the first change.
func TestCoreDownNewerValueSupersedes(t *testing.T) {
	a, b := "SENTINEL-notify-a", "SENTINEL-notify-b"
	sentinels = append(sentinels, a, b)
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprint("valid=", valid), func(t *testing.T) {
			h := newHarness(t, nil)
			h.sync()
			h.ha.checkErr = errors.New("check_config did not answer")
			h.ha.up = false // seen down while the first change waits
			h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": a})
			h.sync()
			h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": b})
			h.sync()
			if got := h.read("secrets.yaml")["notify_key"]; got != b || h.engine.st.Pending == nil {
				t.Fatalf("newer value not written while Core was down: %v, pending %+v", got, h.engine.st.Pending)
			}
			// The newer change inherits the mark: Core may have booted on a.
			if !h.engine.st.Pending.CoreSeenDown {
				t.Fatal("the superseding change lost the seen-down mark")
			}
			h.ha.checkErr, h.ha.checkOK = nil, valid
			h.ha.reset()
			h.sync()
			want := b
			if !valid {
				want = sNotif
			}
			if got := h.read("secrets.yaml")["notify_key"]; got != want || h.engine.st.Pending != nil {
				t.Fatalf("notify_key = %v, want %v; pending %+v", got, want, h.engine.st.Pending)
			}
			if n := strings.Count(h.ha.callList(), "restart_core"); n != 1 {
				t.Fatalf("%d Core restarts, want 1:\n%s", n, h.ha.callList())
			}
			h.assertNoLeak()
		})
	}
}

// Past coreDownTimeout the waiting change may be what keeps Core from
// answering, so the files are restored. It is tried again once Core
// answers; if Core answers and only its check does not, it is held like a
// failed check.
func TestCoreDownTooLongRollsBack(t *testing.T) {
	value := "SENTINEL-notify-long"
	sentinels = append(sentinels, value)
	waitTooLong := func(h *harness) {
		h.sync()
		h.ha.checkErr = errors.New("check_config returned HTTP 502")
		h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
		h.sync()
		h.engine.st.Pending.WaitingSince = time.Now().Add(-coreDownTimeout - time.Minute)
	}

	h := newHarness(t, nil)
	waitTooLong(h)
	for range 2 {
		h.ha.up = false // nothing answers, not even the API root
		st := h.sync()
		if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || !h.engine.st.HeldForCore || h.engine.st.Pending != nil || st.State != StateError {
			t.Fatalf("not rolled back and held for Core: %v, held %q %v, pending %+v", got, h.engine.st.HeldBack, h.engine.st.HeldForCore, h.engine.st.Pending)
		}
	}
	h.ha.checkErr = nil
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != value || h.engine.st.HeldBack != "" || !strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatalf("not tried again once Core answered: %v, held %q, calls:\n%s", got, h.engine.st.HeldBack, h.ha.callList())
	}
	h.assertNoLeak()

	h2 := newHarness(t, nil)
	waitTooLong(h2)
	h2.ha.reset()
	h2.sync() // the API root answers, check_config still does not
	if got := h2.read("secrets.yaml")["notify_key"]; got != sNotif || h2.engine.st.HeldBack == "" || h2.engine.st.HeldForCore {
		t.Fatalf("not held like a failed check: %v, held %q %v", got, h2.engine.st.HeldBack, h2.engine.st.HeldForCore)
	}
	// Core answered throughout, so it never loaded the rejected values:
	// no restart onto the restored files.
	if calls := h2.ha.callList(); strings.Contains(calls, "restart_core") || len(h2.engine.st.RestartPending) != 0 {
		t.Fatalf("restarted a Core that never went down: pending %v, calls:\n%s", h2.engine.st.RestartPending, calls)
	}
	h2.ha.reset()
	h2.sync()
	if strings.Contains(h2.ha.callList(), "check_config") {
		t.Fatalf("held change retried:\n%s", h2.ha.callList())
	}
	h2.assertNoLeak()

	// Held for Core, then written again once Core answers, then rejected:
	// Core was down, so it is restarted onto the restored files.
	h3 := newHarness(t, nil)
	waitTooLong(h3)
	h3.ha.up = false
	h3.sync()
	h3.ha.checkErr, h3.ha.checkOK = nil, false
	h3.ha.reset()
	h3.sync()
	if got := h3.read("secrets.yaml")["notify_key"]; got != sNotif || !strings.Contains(h3.ha.callList(), "restart_core") {
		t.Fatalf("not restarted onto the restored files: %v, calls:\n%s", got, h3.ha.callList())
	}
	h3.assertNoLeak()

	// The same, with the hold lifted by Sync now instead: Core was still
	// down, so a rejection restarts it onto the restored files.
	h4 := newHarness(t, nil)
	waitTooLong(h4)
	h4.ha.up = false
	h4.sync()
	h4.ha.up, h4.ha.checkErr, h4.ha.checkOK = true, nil, false
	h4.engine.SyncNow()
	for deadline := time.Now().Add(5 * time.Second); ; {
		h4.engine.runMu.Lock()
		lifted := h4.engine.st.HeldBack == ""
		h4.engine.runMu.Unlock()
		if lifted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Sync now did not lift the hold")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h4.ha.reset()
	h4.sync()
	if got := h4.read("secrets.yaml")["notify_key"]; got != sNotif || !strings.Contains(h4.ha.callList(), "restart_core") {
		t.Fatalf("not restarted onto the restored files after Sync now: %v, calls:\n%s", got, h4.ha.callList())
	}
	h4.assertNoLeak()
}

// A hold 0.1.12 made because Core did not answer is lifted on start; a hold
// for a check Core failed stays.
func TestOlderCoreDownHoldIsLifted(t *testing.T) {
	h := newHarness(t, nil)
	for reason, lifted := range map[string]bool{
		"the configuration check failed: check_config returned HTTP 502":                              true,
		"the configuration check failed: check_config did not answer":                                 true,
		"the configuration check failed: check_config returned HTTP 500":                              false,
		"the configuration check failed: Invalid config for 'mqtt' (details in Home Assistant's log)": false,
		"Home Assistant did not answer the configuration check for 10 minutes":                        false,
	} {
		h.engine.st.HeldBack, h.engine.st.HeldBackReason = "sig", reason
		if err := h.engine.st.Save(h.engine.cfg.StatePath); err != nil {
			t.Fatal(err)
		}
		e2, err := New(h.engine.cfg, h.connect, h.ha, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (e2.st.HeldBack == "") != lifted {
			t.Errorf("%q: held %q, want lifted %v", reason, e2.st.HeldBack, lifted)
		}
	}
}

// staleOnDisk is CoreStale as state.json holds it.
func (h *harness) staleOnDisk() map[string][]string {
	h.t.Helper()
	st, err := state.Load(h.engine.cfg.StatePath)
	if err != nil {
		h.t.Fatal(err)
	}
	return st.CoreStale
}

// plannedCycle runs SyncOnce's steps up to the plan, for a test that stops
// the engine between two of the steps after it.
func (h *harness) plannedCycle() *cycle {
	h.t.Helper()
	ctx := context.Background()
	e := h.engine
	vaults, err := e.connect.Vaults(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	c := &cycle{}
	fetched, err := e.fetch(ctx, vaults, c)
	if err != nil {
		h.t.Fatal(err)
	}
	c.catalog = discover.Build(fetched, nil)
	if err := e.rescan(); err != nil {
		h.t.Fatal(err)
	}
	c.addonRefs = e.addonRefsCached(ctx)
	e.plan(c)
	return c
}

// waitSeenDown writes value for notify_key while Core does not answer its
// check, and its API root does not answer either: the change waits, marked
// CoreSeenDown.
func (h *harness) waitSeenDown(version int, value string) {
	h.t.Helper()
	h.ha.checkErr = errors.New("check_config did not answer")
	h.ha.up = false
	h.connect.set("i5", "homeassistant notify", version, map[string]string{"notify_key": value})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown {
		h.t.Fatalf("change not waiting with Core seen down: %+v", p)
	}
}

// A newer value that puts the original back while a change waits for a
// Core seen down: nothing is left to write, so no change takes the mark
// over. It is kept in state.json and acted on once Core answers, once: a
// restart, or with notify a restart asked for.
func TestCoreDownRevertedChangeRestartsCoreOnce(t *testing.T) {
	for _, mode := range []string{"auto", "notify"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(o *options.Options) { o.CoreRestart = mode })
			h.sync()
			value := "SENTINEL-notify-reverted-" + mode
			sentinels = append(sentinels, value)
			h.waitSeenDown(2, value)

			h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": sNotif})
			h.ha.reset()
			h.sync()
			if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.Pending != nil {
				t.Fatalf("not rolled back to the original: %v, pending %+v", got, h.engine.st.Pending)
			}
			if !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
				t.Fatalf("mark not saved: %s", readOr(h.engine.cfg.StatePath))
			}

			// Still down: nothing happens yet.
			h.ha.up = false
			h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, "restart_core") || strings.Contains(calls, "notify "+notifyRestart) || len(h.staleOnDisk()) == 0 {
				t.Fatalf("acted while Core was down, mark %v:\n%s", h.staleOnDisk(), calls)
			}

			h.ha.reset()
			st := h.sync()
			calls := h.ha.callList()
			if mode == "auto" && (strings.Count(calls, "restart_core") != 1 || !strings.Contains(calls, "wait_healthy")) {
				t.Fatalf("want one restart once Core answered:\n%s", calls)
			}
			if mode == "notify" && (strings.Contains(calls, "restart_core") || !strings.Contains(calls, "notify "+notifyRestart) || !slices.Contains(st.RestartPending, "notify")) {
				t.Fatalf("no restart asked for: pending %v, calls:\n%s", st.RestartPending, calls)
			}
			if len(h.staleOnDisk()) != 0 {
				t.Fatalf("mark kept after it was acted on: %v", h.staleOnDisk())
			}

			// Acted on once: the next cycle does nothing more.
			h.ha.reset()
			h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, "restart_core") || strings.Contains(calls, "notify "+notifyRestart) {
				t.Fatalf("acted twice:\n%s", calls)
			}
			h.assertNoLeak()
		})
	}
}

// A newer value whose change is one held back earlier replaces a change
// waiting for a Core seen down: write() stops at the hold, and the mark
// stays until Core answers and is restarted.
func TestCoreDownSupersededByAHeldChangeKeepsTheMark(t *testing.T) {
	held, waiting := "SENTINEL-notify-held", "SENTINEL-notify-waiting"
	sentinels = append(sentinels, held, waiting)
	h := newHarness(t, nil)
	h.sync()
	h.ha.checkOK = false
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": held})
	h.sync()
	heldSig := h.engine.st.HeldBack
	if heldSig == "" || h.engine.st.HeldForCore {
		t.Fatalf("rejected change not held: %q %v", heldSig, h.engine.st.HeldForCore)
	}
	h.ha.checkOK = true
	h.waitSeenDown(3, waiting)

	h.connect.set("i5", "homeassistant notify", 4, map[string]string{"notify_key": held})
	h.ha.reset()
	st := h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.Pending != nil || h.engine.st.HeldBack != heldSig {
		t.Fatalf("notify_key %v, pending %+v, held %q", got, h.engine.st.Pending, h.engine.st.HeldBack)
	}
	if !strings.Contains(fmt.Sprint(st.Problems), "Update held back") || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
		t.Fatalf("held change did not keep the mark: %v, problems %+v", h.staleOnDisk(), st.Problems)
	}

	h.ha.checkErr = nil
	h.ha.reset()
	h.sync()
	if n := strings.Count(h.ha.callList(), "restart_core"); n != 1 || len(h.staleOnDisk()) != 0 {
		t.Fatalf("%d restarts, mark %v:\n%s", n, h.staleOnDisk(), h.ha.callList())
	}
	h.ha.reset()
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatalf("restarted again:\n%s", h.ha.callList())
	}
	h.assertNoLeak()
}

// A newer value whose signature differs from a hold for Core is written as
// a new change that carries the mark: rejected, it restarts Core onto the
// restored files.
func TestNewerValueAfterAHoldForCoreCarriesTheMark(t *testing.T) {
	value, newer := "SENTINEL-notify-held-core", "SENTINEL-notify-after-hold"
	sentinels = append(sentinels, value, newer)
	h := newHarness(t, nil)
	h.sync()
	h.ha.checkErr = errors.New("check_config returned HTTP 502")
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
	h.sync()
	h.engine.st.Pending.WaitingSince = time.Now().Add(-coreDownTimeout - time.Minute)
	h.ha.up = false
	h.sync()
	if !h.engine.st.HeldForCore || h.engine.st.Pending != nil || len(h.staleOnDisk()) == 0 {
		t.Fatalf("not held for Core with the mark: held %v, pending %+v, mark %v", h.engine.st.HeldForCore, h.engine.st.Pending, h.staleOnDisk())
	}

	// Core's API answers again, its check still does not.
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": newer})
	h.sync()
	p := h.engine.st.Pending
	if got := h.read("secrets.yaml")["notify_key"]; got != newer || p == nil || !p.CoreSeenDown {
		t.Fatalf("newer change without the mark: %v, pending %+v", got, p)
	}
	if len(h.staleOnDisk()) != 0 {
		t.Fatalf("mark not moved to the change in the same save: %v", h.staleOnDisk())
	}

	h.ha.checkErr, h.ha.checkOK = nil, false
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || strings.Count(h.ha.callList(), "restart_core") != 1 {
		t.Fatalf("not restarted once onto the restored files: %v, calls:\n%s", got, h.ha.callList())
	}
	h.assertNoLeak()
}

// The rollback of a superseded change saves the mark itself: a stop before
// write() saves the newer change loses nothing, and the next start's change
// carries it.
func TestCoreDownMarkSurvivesAStopBeforeTheWrite(t *testing.T) {
	a, b := "SENTINEL-notify-stop-a", "SENTINEL-notify-stop-b"
	sentinels = append(sentinels, a, b)
	h := newHarness(t, nil)
	h.sync()
	h.waitSeenDown(2, a)
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": b})
	if err := h.engine.resumePending(context.Background(), h.plannedCycle()); err != nil {
		t.Fatal(err)
	}

	// The add-on stops here and starts again on the same /data.
	e2, err := New(h.engine.cfg, h.connect, h.ha, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e2.st.Pending != nil || !slices.Contains(e2.st.CoreStale["secrets.yaml"], "notify_key") {
		t.Fatalf("state after the rollback: pending %+v, mark %v", e2.st.Pending, e2.st.CoreStale)
	}
	h.engine = e2
	h.ha.checkErr, h.ha.checkOK = nil, false
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || strings.Count(h.ha.callList(), "restart_core") != 1 {
		t.Fatalf("not restarted once onto the restored files: %v, calls:\n%s", got, h.ha.callList())
	}
	h.assertNoLeak()
}

// A newer value that changes only part of what the waiting change did: its
// own refresh reaches template, not notify, so the mark stays after it and
// Core is restarted once. A newer change whose own flow restarts Core is
// TestCoreDownPartlySupersededChangeRestartsCoreOnce.
func TestCoreDownPartlyRevertedChangeRestartsCore(t *testing.T) {
	t0, t1, t2, a := "SENTINEL-tpl-0", "SENTINEL-tpl-1", "SENTINEL-tpl-2", "SENTINEL-notify-part"
	sentinels = append(sentinels, t0, t1, t2, a)
	h := newHarness(t, nil)
	write(t, h.root, "templates.yaml", "- sensor:\n    - name: t\n      state: !secret xiaomi_fan_token\n    - name: u\n      state: !secret tpl_key\n")
	h.connect.set("i7", "homeassistant tpl", 1, map[string]string{"tpl_key": t0})
	h.sync()

	h.ha.checkErr = errors.New("check_config did not answer")
	h.ha.up = false
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": a})
	h.connect.set("i7", "homeassistant tpl", 2, map[string]string{"tpl_key": t1})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown {
		t.Fatalf("change not waiting with Core seen down: %+v", p)
	}

	// notify_key goes back, tpl_key moves again.
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": sNotif})
	h.connect.set("i7", "homeassistant tpl", 3, map[string]string{"tpl_key": t2})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
		t.Fatalf("pending %+v, mark %v", p, h.staleOnDisk())
	}

	h.ha.checkErr = nil
	h.ha.reset()
	h.sync()
	if calls := h.ha.callList(); !strings.Contains(calls, "service template.reload") || strings.Contains(calls, "restart_core") || h.engine.st.Pending != nil {
		t.Fatalf("pending %+v, calls:\n%s", h.engine.st.Pending, calls)
	}
	h.ha.reset()
	h.sync()
	if n := strings.Count(h.ha.callList(), "restart_core"); n != 1 || len(h.staleOnDisk()) != 0 {
		t.Fatalf("%d restarts, mark %v:\n%s", n, h.staleOnDisk(), h.ha.callList())
	}
	h.ha.reset()
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatalf("restarted again:\n%s", h.ha.callList())
	}
	h.assertNoLeak()
}

// A restart Core refuses for a change that waited for a Core seen down:
// Core may run on the new values while the files hold the previous ones,
// so it is restarted once it answers, and refused again, a restart is
// asked for.
func TestRefusedRestartAfterCoreSeenDownAsksForARestart(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.ha.checkErr = errors.New("check_config did not answer")
	h.ha.up = false
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown {
		t.Fatalf("change not waiting with Core seen down: %+v", p)
	}
	h.ha.checkErr = nil
	h.ha.restartErr = &ha.StatusError{Path: "/core/api/services/homeassistant/restart", Code: 500, Detail: "SENTINEL-refused-detail"}
	sentinels = append(sentinels, "SENTINEL-refused-detail")
	h.sync()
	if got := h.read("secrets.yaml")["xiaomi_fan_token"]; got != sFan || h.engine.st.HeldBack == "" || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "xiaomi_fan_token") {
		t.Fatalf("not rolled back with the mark: %v, held %q, mark %v", got, h.engine.st.HeldBack, h.staleOnDisk())
	}

	h.ha.reset()
	st := h.sync()
	calls := h.ha.callList()
	if strings.Count(calls, "restart_core") != 1 || !strings.Contains(calls, "notify "+notifyRestart) || !slices.Contains(st.RestartPending, "xiaomi_miio") || len(h.staleOnDisk()) != 0 {
		t.Fatalf("pending %v, mark %v, calls:\n%s", st.RestartPending, h.staleOnDisk(), calls)
	}
	h.ha.reset()
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatalf("restarted again:\n%s", h.ha.callList())
	}
	h.assertNoLeak()
}

// A state.json written by 0.1.17 has no core_stale: it loads with the mark
// unset, a change waiting with Core seen down is finished as before, and a
// hold for Core from then restarts nothing by itself.
func TestStateFrom0117LoadsWithoutTheMark(t *testing.T) {
	value := "SENTINEL-notify-0117"
	sentinels = append(sentinels, value)
	h := newHarness(t, nil)
	h.sync()
	h.waitSeenDown(2, value)
	raw := readOr(h.engine.cfg.StatePath)
	if strings.Contains(raw, "core_stale") || !strings.Contains(raw, `"core_seen_down": true`) {
		t.Fatalf("state.json is not shaped like 0.1.17's:\n%s", raw)
	}
	e2, err := New(h.engine.cfg, h.connect, h.ha, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e2.st.CoreStale != nil || e2.st.Pending == nil || !e2.st.Pending.CoreSeenDown {
		t.Fatalf("mark %v, pending %+v", e2.st.CoreStale, e2.st.Pending)
	}
	h.engine = e2
	h.ha.checkErr = nil
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != value || h.engine.st.Pending != nil || strings.Count(h.ha.callList(), "restart_core") != 1 {
		t.Fatalf("not applied as before: %v, pending %+v, calls:\n%s", got, h.engine.st.Pending, h.ha.callList())
	}

	old := `{"version": 1, "keys": {}, "managed": {}, "held_back": "secrets.yaml:notify_key:0123", "held_back_reason": "Home Assistant did not answer the configuration check for 10 minutes", "held_for_core": true}`
	if err := os.WriteFile(h.engine.cfg.StatePath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	e3, err := New(h.engine.cfg, h.connect, h.ha, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e3.st.CoreStale != nil || !e3.st.HeldForCore {
		t.Fatalf("mark %v, held for Core %v", e3.st.CoreStale, e3.st.HeldForCore)
	}
	h.engine = e3
	h.ha.reset()
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") || strings.Contains(readOr(h.engine.cfg.StatePath), "core_stale") {
		t.Fatalf("a 0.1.17 hold set the mark:\n%s", h.ha.callList())
	}
	h.assertNoLeak()
}

// syncNow presses Sync now and waits until it has lifted the hold.
func (h *harness) syncNow() {
	h.t.Helper()
	h.engine.SyncNow()
	for deadline := time.Now().Add(5 * time.Second); ; {
		h.engine.runMu.Lock()
		lifted := h.engine.st.HeldBack == ""
		h.engine.runMu.Unlock()
		if lifted {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatal("Sync now did not lift the hold")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// holdFor0117 leaves notify_key's change held for Core the way 0.1.17 saved
// it: it waited past coreDownTimeout with Core down, and state.json has no
// core_stale. The engine starts again on that file.
func (h *harness) holdFor0117(value string) {
	h.t.Helper()
	h.ha.checkErr = errors.New("check_config returned HTTP 502")
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
	h.sync()
	h.engine.st.Pending.WaitingSince = time.Now().Add(-coreDownTimeout - time.Minute)
	h.ha.up = false
	h.sync()
	st, err := state.Load(h.engine.cfg.StatePath)
	if err != nil {
		h.t.Fatal(err)
	}
	if !st.HeldForCore || st.Pending != nil {
		h.t.Fatalf("not held for Core: %v, pending %+v", st.HeldForCore, st.Pending)
	}
	st.CoreStale = nil
	if err := st.Save(h.engine.cfg.StatePath); err != nil {
		h.t.Fatal(err)
	}
	e2, err := New(h.engine.cfg, h.connect, h.ha, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = e2
}

// Sync now on a hold for Core that 0.1.17 saved (no core_stale): the next
// change is marked as 0.1.17 marked it, whether it is the held change or a
// newer one, so a rejection restarts Core onto the restored files, once.
func TestSyncNowOnA0117HoldForCoreKeepsTheMark(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(fmt.Sprint("newer=", newer), func(t *testing.T) {
			held := fmt.Sprint("SENTINEL-notify-0117-held-", newer)
			later := fmt.Sprint("SENTINEL-notify-0117-newer-", newer)
			sentinels = append(sentinels, held, later)
			h := newHarness(t, nil)
			h.sync()
			h.holdFor0117(held)
			if newer {
				h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": later})
			}
			h.ha.checkErr, h.ha.checkOK = nil, false
			h.syncNow()
			h.ha.reset()
			h.sync()
			calls := h.ha.callList()
			if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || strings.Count(calls, "restart_core") != 1 || !strings.Contains(calls, "wait_healthy") {
				t.Fatalf("not restarted once onto the restored files: %v, calls:\n%s", got, calls)
			}
			h.ha.reset()
			h.sync()
			if strings.Contains(h.ha.callList(), "restart_core") || len(h.staleOnDisk()) != 0 {
				t.Fatalf("acted twice, mark %v:\n%s", h.staleOnDisk(), h.ha.callList())
			}
			h.assertNoLeak()
		})
	}
}

// A change that waited for a Core seen down and is then rejected: fail2
// restarts Core onto the restored files (notify: asks for that restart),
// which settles the mark the rollback set. The next cycle does nothing more.
func TestCoreDownRejectedChangeActsOnce(t *testing.T) {
	for _, mode := range []string{"auto", "notify"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(o *options.Options) { o.CoreRestart = mode })
			h.sync()
			value := "SENTINEL-notify-rejected-" + mode
			sentinels = append(sentinels, value)
			h.waitSeenDown(2, value)
			h.ha.checkErr, h.ha.checkOK = nil, false
			h.ha.reset()
			st := h.sync()
			calls := h.ha.callList()
			if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.HeldBack == "" {
				t.Fatalf("not rolled back and held: %v, held %q", got, h.engine.st.HeldBack)
			}
			if mode == "auto" && strings.Count(calls, "restart_core") != 1 {
				t.Fatalf("want one restart onto the restored files:\n%s", calls)
			}
			if mode == "notify" && (strings.Contains(calls, "restart_core") || !slices.Contains(st.RestartPending, "notify")) {
				t.Fatalf("no restart asked for: pending %v, calls:\n%s", st.RestartPending, calls)
			}
			if len(h.staleOnDisk()) != 0 {
				t.Fatalf("mark kept after it was acted on: %v", h.staleOnDisk())
			}

			h.ha.reset()
			h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, "restart_core") || strings.Contains(calls, "notify "+notifyRestart) || len(h.staleOnDisk()) != 0 {
				t.Fatalf("acted twice, mark %v:\n%s", h.staleOnDisk(), calls)
			}
			h.assertNoLeak()
		})
	}
}

// A restart that does not happen after Core was seen down, refused for the
// restart onto the restored files of a rejected change, or for the second
// restart after Core did not come back on the new values: the notification
// says it failed, and the next cycle does not act on the mark again.
func TestFailedRestartAfterCoreSeenDownActsOnce(t *testing.T) {
	refused := &ha.StatusError{Path: "/core/api/services/homeassistant/restart", Code: 500}
	for _, tc := range []struct {
		name    string
		prepare func(h *harness)
	}{
		{"rejected-change", func(h *harness) {
			h.ha.checkOK = false
			h.ha.restartErr = refused
		}},
		{"second-restart", func(h *harness) {
			h.ha.healthyBack = false
			h.ha.onWaitHealthy = func() {
				h.ha.mu.Lock()
				h.ha.restartErr = refused
				h.ha.mu.Unlock()
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.sync()
			value := "SENTINEL-notify-restart-failed-" + tc.name
			sentinels = append(sentinels, value)
			h.waitSeenDown(2, value)
			h.ha.checkErr = nil
			tc.prepare(h)
			h.ha.reset()
			h.sync()
			calls := h.ha.callList()
			if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.HeldBack == "" || !strings.Contains(calls, "notify "+notifyError) {
				t.Fatalf("not rolled back and told: %v, held %q, calls:\n%s", got, h.engine.st.HeldBack, calls)
			}
			if len(h.staleOnDisk()) != 0 {
				t.Fatalf("mark kept after the failed restart: %v", h.staleOnDisk())
			}

			h.ha.mu.Lock()
			h.ha.restartErr, h.ha.onWaitHealthy, h.ha.healthyBack = nil, nil, true
			h.ha.mu.Unlock()
			h.ha.reset()
			h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, "restart_core") || strings.Contains(calls, "notify "+notifyRestart) {
				t.Fatalf("acted twice:\n%s", calls)
			}
			h.assertNoLeak()
		})
	}
}

// partlySuperseded leaves a change that moved notify_key and
// xiaomi_fan_token waiting for a Core seen down, then a newer value puts
// notify_key back and moves xiaomi_fan_token again: the newer change
// reaches xiaomi_miio and template but not notify, so the mark stays next
// to it.
func (h *harness) partlySuperseded(a, fanA, fanB string) {
	h.t.Helper()
	h.ha.checkErr = errors.New("check_config did not answer")
	h.ha.up = false
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": a})
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": fanA})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown {
		h.t.Fatalf("change not waiting with Core seen down: %+v", p)
	}
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": sNotif})
	h.connect.set("i1", "homeassistant fan", 3, map[string]string{"xiaomi_fan_token": fanB})
	h.sync()
	if p := h.engine.st.Pending; p == nil || !p.CoreSeenDown || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
		h.t.Fatalf("pending %+v, mark %v", p, h.staleOnDisk())
	}
}

// A newer change that reaches only part of what a change replaced while
// Core was seen down, and restarts Core itself: that restart loads every
// file as it is, so it settles the mark, and Core is not restarted again.
func TestCoreDownPartlySupersededChangeRestartsCoreOnce(t *testing.T) {
	a, fanA, fanB := "SENTINEL-notify-ps-a", "SENTINEL-fan-ps-a", "SENTINEL-fan-ps-b"
	sentinels = append(sentinels, a, fanA, fanB)
	h := newHarness(t, nil)
	h.sync()
	h.partlySuperseded(a, fanA, fanB)

	h.ha.checkErr = nil
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["xiaomi_fan_token"]; got != fanB || h.engine.st.Pending != nil || strings.Count(h.ha.callList(), "restart_core") != 1 || len(h.staleOnDisk()) != 0 {
		t.Fatalf("xiaomi_fan_token %v, pending %+v, mark %v, calls:\n%s", got, h.engine.st.Pending, h.staleOnDisk(), h.ha.callList())
	}
	h.ha.reset()
	h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") {
		t.Fatalf("restarted again:\n%s", h.ha.callList())
	}
	h.assertNoLeak()
}

// The same with core_restart notify: the newer change asks for a restart for
// xiaomi_miio, and that one request also covers notify, which may still use
// the replaced notify_key. A restart from Home Assistant's UI clears it, and
// nothing is asked again.
func TestCoreDownPartlySupersededChangeAsksForOneRestart(t *testing.T) {
	a, fanA, fanB := "SENTINEL-notify-pn-a", "SENTINEL-fan-pn-a", "SENTINEL-fan-pn-b"
	sentinels = append(sentinels, a, fanA, fanB)
	h := newHarness(t, func(o *options.Options) { o.CoreRestart = "notify" })
	h.sync()
	h.partlySuperseded(a, fanA, fanB)

	// Core answers; it started while it was down, so the pushed sensor is
	// gone, and that start may have read the replaced notify_key.
	h.ha.checkErr, h.ha.coreRestarted = nil, true
	h.ha.reset()
	st := h.sync()
	calls := h.ha.callList()
	if strings.Count(calls, "notify "+notifyRestart) != 1 || strings.Contains(calls, "restart_core") {
		t.Fatalf("want one restart notice:\n%s", calls)
	}
	if !slices.Contains(st.RestartPending, "notify") || !slices.Contains(st.RestartPending, "xiaomi_miio") || len(h.staleOnDisk()) != 0 {
		t.Fatalf("restart pending %v, mark %v", st.RestartPending, h.staleOnDisk())
	}

	// The sensor is back; the next cycle asks nothing more.
	h.ha.coreRestarted = false
	h.ha.reset()
	st = h.sync()
	if strings.Contains(h.ha.callList(), "notify "+notifyRestart) || len(st.RestartPending) == 0 {
		t.Fatalf("restart pending %v, calls:\n%s", st.RestartPending, h.ha.callList())
	}

	// The owner restarts Home Assistant from its UI.
	h.ha.coreRestarted = true
	h.ha.reset()
	st = h.sync()
	if strings.Contains(h.ha.callList(), "notify "+notifyRestart) || len(st.RestartPending) != 0 {
		t.Fatalf("asked again after the restart: pending %v, calls:\n%s", st.RestartPending, h.ha.callList())
	}
	h.assertNoLeak()
}

// With core_restart notify, a change that takes the mark over and asks for a
// restart itself: a newer value that replaces all of a change waiting for a
// Core seen down, or a change held for Core written again once Core answers.
// Core started while it was down, before this change was written, so the
// sensor it lost then is not the restart asked for: the request stays until
// Home Assistant restarts after it.
func TestTakenOverMarkKeepsTheRestartRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare leaves b written or held, with the mark taken over or
		// still in CoreStale, while Core does not answer.
		prepare func(h *harness, a, b string)
	}{
		{"superseded", func(h *harness, a, b string) {
			h.waitSeenDown(2, a)
			h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": b})
			h.sync()
		}},
		{"hold-lifted", func(h *harness, _, b string) {
			h.ha.checkErr = errors.New("check_config returned HTTP 502")
			h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": b})
			h.sync()
			h.engine.st.Pending.WaitingSince = time.Now().Add(-coreDownTimeout - time.Minute)
			h.ha.up = false
			h.sync()
			if !h.engine.st.HeldForCore || len(h.staleOnDisk()) == 0 {
				h.t.Fatalf("not held for Core with the mark: held %v, mark %v", h.engine.st.HeldForCore, h.staleOnDisk())
			}
			h.ha.up = false // still down when it is retried
			h.sync()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := "SENTINEL-notify-to-a-"+tc.name, "SENTINEL-notify-to-b-"+tc.name
			sentinels = append(sentinels, a, b)
			h := newHarness(t, func(o *options.Options) { o.CoreRestart = "notify" })
			h.sync()
			// Core goes down: it takes no pushed state until it answers.
			h.ha.stateErr = errors.New("connection refused")
			tc.prepare(h, a, b)
			if tc.name == "superseded" {
				if p := h.engine.st.Pending; h.read("secrets.yaml")["notify_key"] != b || p == nil || !p.CoreSeenDown || len(h.staleOnDisk()) != 0 {
					t.Fatalf("pending %+v, mark %v", p, h.staleOnDisk())
				}
			}

			// Core answers; it started while it was down, so the pushed
			// sensor is gone.
			h.ha.checkErr, h.ha.stateErr, h.ha.coreRestarted = nil, nil, true
			h.ha.reset()
			st := h.sync()
			calls := h.ha.callList()
			if h.read("secrets.yaml")["notify_key"] != b || h.engine.st.Pending != nil || len(h.staleOnDisk()) != 0 {
				t.Fatalf("not applied: pending %+v, mark %v", h.engine.st.Pending, h.staleOnDisk())
			}
			if strings.Count(calls, "notify "+notifyRestart) != 1 || strings.Contains(calls, "dismiss "+notifyRestart) || strings.Contains(calls, "restart_core") || !slices.Contains(st.RestartPending, "notify") {
				t.Fatalf("restart pending %v, calls:\n%s", st.RestartPending, calls)
			}

			// The sensor is back; the request stays and is not asked again.
			h.ha.coreRestarted = false
			h.ha.reset()
			st = h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, notifyRestart) || !slices.Contains(st.RestartPending, "notify") {
				t.Fatalf("restart pending %v, calls:\n%s", st.RestartPending, calls)
			}

			// The owner restarts Home Assistant from its UI.
			h.ha.coreRestarted = true
			h.ha.reset()
			st = h.sync()
			if calls := h.ha.callList(); strings.Contains(calls, "notify "+notifyRestart) || !strings.Contains(calls, "dismiss "+notifyRestart) || len(st.RestartPending) != 0 {
				t.Fatalf("restart pending %v, calls:\n%s", st.RestartPending, calls)
			}
			h.assertNoLeak()
		})
	}
}

// The save that moves the mark to a newer change fails: the mark stays in
// memory as it is on disk, and the next cycle's change still carries it.
func TestCoreDownMarkSurvivesAFailedSave(t *testing.T) {
	value, newer := "SENTINEL-notify-save-held", "SENTINEL-notify-save-newer"
	sentinels = append(sentinels, value, newer)
	h := newHarness(t, nil)
	h.sync()
	h.ha.checkErr = errors.New("check_config returned HTTP 502")
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": value})
	h.sync()
	h.engine.st.Pending.WaitingSince = time.Now().Add(-coreDownTimeout - time.Minute)
	h.ha.up = false
	h.sync()
	if !h.engine.st.HeldForCore || len(h.staleOnDisk()) == 0 {
		t.Fatalf("not held for Core with the mark: held %v, mark %v", h.engine.st.HeldForCore, h.staleOnDisk())
	}

	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": newer})
	statePath := h.engine.cfg.StatePath
	h.engine.cfg.StatePath = filepath.Join(h.data, "gone", "state.json")
	h.sync()
	h.engine.cfg.StatePath = statePath
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.Pending != nil {
		t.Fatalf("written without its state saved: %v, pending %+v", got, h.engine.st.Pending)
	}
	if !slices.Contains(h.engine.st.CoreStale["secrets.yaml"], "notify_key") || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
		t.Fatalf("mark lost: memory %v, disk %v", h.engine.st.CoreStale, h.staleOnDisk())
	}

	h.sync()
	if p := h.engine.st.Pending; h.read("secrets.yaml")["notify_key"] != newer || p == nil || !p.CoreSeenDown || len(h.staleOnDisk()) != 0 {
		t.Fatalf("retry without the mark: pending %+v, mark %v", p, h.staleOnDisk())
	}
	h.ha.checkErr, h.ha.checkOK = nil, false
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || strings.Count(h.ha.callList(), "restart_core") != 1 {
		t.Fatalf("not restarted once onto the restored files: %v, calls:\n%s", got, h.ha.callList())
	}
	h.assertNoLeak()
}

// A mark whose keys no integration's YAML uses any more is dropped without
// a restart or a notice.
func TestCoreDownMarkWithNoIntegrationLeftIsDropped(t *testing.T) {
	value := "SENTINEL-notify-unused"
	sentinels = append(sentinels, value)
	h := newHarness(t, nil)
	h.sync()
	h.waitSeenDown(2, value)
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": sNotif})
	h.sync()
	if h.engine.st.Pending != nil || !slices.Contains(h.staleOnDisk()["secrets.yaml"], "notify_key") {
		t.Fatalf("pending %+v, mark %v", h.engine.st.Pending, h.staleOnDisk())
	}

	write(t, h.root, "configuration.yaml", "xiaomi_miio:\n  token: !secret xiaomi_fan_token\ntemplate: !include templates.yaml\n")
	h.ha.reset()
	h.sync()
	if calls := h.ha.callList(); strings.Contains(calls, "restart_core") || strings.Contains(calls, "notify "+notifyRestart) || len(h.staleOnDisk()) != 0 {
		t.Fatalf("mark %v, calls:\n%s", h.staleOnDisk(), calls)
	}
	h.assertNoLeak()
}

func TestNotifyModeAndDryRun(t *testing.T) {
	h := newHarness(t, func(o *options.Options) { o.CoreRestart = "notify" })
	h.sync()
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	st := h.sync()
	if strings.Contains(h.ha.callList(), "restart_core") || len(st.RestartPending) == 0 || !strings.Contains(h.ha.callList(), "notify onepassword_secrets_restart") {
		t.Fatalf("notify mode: pending %v calls:\n%s", st.RestartPending, h.ha.callList())
	}
	if err := h.engine.RestartCoreNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := h.engine.Status(); len(h.engine.st.RestartPending) != 0 {
		t.Fatalf("pending not cleared: %v", st.RestartPending)
	}

	d := newHarness(t, func(o *options.Options) { o.DryRun = true })
	before := readOr(filepath.Join(d.root, "secrets.yaml"))
	st = d.sync()
	if readOr(filepath.Join(d.root, "secrets.yaml")) != before {
		t.Fatal("dry run wrote the file")
	}
	if _, err := os.Stat(filepath.Join(d.root, "zigbee2mqtt/secret.yaml")); err == nil {
		t.Fatal("dry run created a file")
	}
	var pending int
	for _, r := range st.Secrets {
		if r.State == RowPending {
			pending++
		}
	}
	if pending == 0 || !strings.HasPrefix(st.Detail, "Dry run") {
		t.Fatalf("dry run status: %s %+v", st.Detail, st.Files)
	}
	d.assertNoLeak()
}

func TestConflictKeepsLastGoodAndMissingIsReported(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.connect.set("i9", "duplicate", 1, map[string]string{"xiaomi_fan_token": "SENTINEL-dup"})
	sentinels = append(sentinels, "SENTINEL-dup")
	write(t, h.root, "configuration.yaml", readOr(filepath.Join(h.root, "configuration.yaml"))+"other:\n  k: !secret not_anywhere\n")
	st := h.sync()
	if h.read("secrets.yaml")["xiaomi_fan_token"] != sFan {
		t.Fatal("conflicted key lost its last good value")
	}
	var titles []string
	for _, p := range st.Problems {
		titles = append(titles, p.Title)
	}
	joined := strings.Join(titles, "|")
	if !strings.Contains(joined, "xiaomi_fan_token comes from more than one field") || !strings.Contains(joined, "not_anywhere is missing") || st.State != StateError {
		t.Fatalf("problems = %v state %s", titles, st.State)
	}
	h.assertNoLeak()

	// A key only an ESPHome device uses is a warning; one whose name
	// cannot be a 1Password label says to rename it.
	h2 := newHarness(t, nil)
	write(t, h2.root, "esphome/iot.yaml", "wifi:\n  ssid: !secret wifi_ssid_IOT\n")
	st = h2.sync()
	var p Problem
	for _, q := range st.Problems {
		if q.Key == "wifi_ssid_IOT" {
			p = q
		}
	}
	if p.Severity != "warning" || !strings.Contains(p.Fix, "rename wifi_ssid_IOT") || st.State != StateAttention {
		t.Fatalf("esphome-only missing key = %+v, state %s", p, st.State)
	}
}

func TestRefusesSymlinkOutsideRoot(t *testing.T) {
	h := newHarness(t, nil)
	outside := filepath.Join(t.TempDir(), "target.yaml")
	write(t, filepath.Dir(outside), "target.yaml", "a: b\n")
	if err := os.Remove(filepath.Join(h.root, "secrets.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(h.root, "secrets.yaml")); err != nil {
		t.Fatal(err)
	}
	st := h.sync()
	if readOr(outside) != "a: b\n" {
		t.Fatal("wrote through a symlink out of the config directory")
	}
	if st.State != StateError {
		t.Fatalf("state = %s", st.State)
	}
}

func TestUnconfiguredAndNotSynced(t *testing.T) {
	h := newHarness(t, func(o *options.Options) { o.ConnectToken = "" })
	if st := h.sync(); st.State != StateUnconfigured || len(st.Setup) == 0 || st.Setup[1].Done {
		t.Fatalf("unconfigured = %+v", st)
	}
	h2 := newHarness(t, nil)
	h2.connect.healthy = false
	if st := h2.sync(); st.State != StateStarting {
		t.Fatalf("not synced = %s", st.State)
	}
}

type fakeProcs []connectd.ProcState

func (f fakeProcs) Status() []connectd.ProcState { return f }

func TestConnectDownAndCrashLooping(t *testing.T) {
	h := newHarness(t, nil)
	h.connect.down = true
	if st := h.sync(); st.State != StateError || st.Headline != "Connect is not answering" {
		t.Fatalf("down = %s %q", st.State, st.Headline)
	}
	looping := fakeProcs{
		{Name: "connect-api", Restarts: 1, QuickExits: 1, LastExitAt: time.Now()},
		{Name: "connect-sync", Restarts: 5, QuickExits: 3, LastExitAt: time.Now().Add(-10 * time.Second)},
	}
	h.engine.procs = looping
	if st := h.sync(); st.State != StateError || st.Headline != "Connect keeps stopping" {
		t.Fatalf("crash loop = %s %q", st.State, st.Headline)
	}
	for _, procs := range []fakeProcs{
		{{Name: "connect-sync", Restarts: 2, QuickExits: 2, LastExitAt: time.Now()}},
		{{Name: "connect-sync", Restarts: 9, QuickExits: 1, LastExitAt: time.Now()}},
		{{Name: "connect-sync", Restarts: 5, QuickExits: 5, LastExitAt: time.Now().Add(-time.Hour)}},
	} {
		h.engine.procs = procs
		if st := h.sync(); st.Headline != "Connect is not answering" {
			t.Fatalf("%+v: headline = %q", procs, st.Headline)
		}
	}

	// connect-api answers /health with connect-sync down once its
	// database exists: the loop must still be named, not "waiting".
	h.connect.down = false
	h.connect.healthy = false
	h.engine.procs = looping
	if st := h.sync(); st.State != StateError || st.Headline != "Connect keeps stopping" {
		t.Fatalf("sync crash loop = %s %q", st.State, st.Headline)
	}
	h.engine.procs = nil
	if st := h.sync(); st.State != StateStarting {
		t.Fatalf("not synced = %s", st.State)
	}
}

func TestConnectStartingIsNotAnError(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	managed := h.engine.Status().Counts.Managed
	h.connect.down = true
	h.engine.procs = fakeProcs{
		{Name: "connect-sync", Running: true, StartedAt: time.Now().Add(-2 * time.Second)},
		{Name: "connect-api", Running: true, StartedAt: time.Now().Add(-2 * time.Second)},
	}
	st := h.sync()
	if st.State != StateStarting || st.Headline != "Starting Connect" || st.Counts.Managed != managed || managed == 0 {
		t.Fatalf("just started = %s %q managed %d/%d", st.State, st.Headline, st.Counts.Managed, managed)
	}
	h.ha.mu.Lock()
	calls := strings.Join(h.ha.calls, "\n")
	h.ha.mu.Unlock()
	if strings.Contains(calls, "notify "+notifyError) {
		t.Fatalf("error notification while Connect starts:\n%s", calls)
	}
	h.engine.procs = fakeProcs{{Name: "connect-api", Running: true, StartedAt: time.Now().Add(-5 * time.Minute)}}
	if st := h.sync(); st.State != StateError || st.Headline != "Connect is not answering" {
		t.Fatalf("long down = %s %q", st.State, st.Headline)
	}
}

func TestCheckConfigTextNeverLeaks(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.ha.checkOK = false
	h.ha.checkReason = "Invalid config for 'notify' at configuration.yaml, line 4: expected a url, got 'SENTINEL-notify-3'"
	sentinels = append(sentinels, "SENTINEL-notify-3")
	h.connect.set("i5", "homeassistant notify", 3, map[string]string{"notify_key": "SENTINEL-notify-3"})
	st := h.sync()
	if st.State != StateError || !strings.Contains(st.Detail, "Invalid config for 'notify' at configuration.yaml, line 4") {
		t.Fatalf("status = %s %q", st.State, st.Detail)
	}
	h.assertNoLeak()
}

func TestMissingVaultRemovesNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.engine.cfg.Options.Vaults = []string{"homeassistant", "gone"}
	h.connect.mu.Lock()
	delete(h.connect.items, "i4") // gitops_git_token vanishes from the view too
	h.connect.mu.Unlock()
	st := h.sync()
	if h.read("secrets.yaml")["gitops_git_token"] != sGitTok {
		t.Fatal("a key was removed while a vault was missing")
	}
	if st.State != StateError {
		t.Fatalf("state = %s", st.State)
	}
}

func TestRefusedRestartIsAFailure(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.ha.restartErr = &ha.StatusError{Path: "/core/api/services/homeassistant/restart", Code: 500, Detail: "SENTINEL-in-detail"}
	sentinels = append(sentinels, "SENTINEL-in-detail")
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	st := h.sync()
	if h.read("secrets.yaml")["xiaomi_fan_token"] != sFan {
		t.Fatal("a refused restart was taken as applied")
	}
	if strings.Contains(h.ha.callList(), "wait_healthy") || st.State != StateError {
		t.Fatalf("state %s calls:\n%s", st.State, h.ha.callList())
	}
	// Core never went down, so no second restart: template, which reloaded
	// the new value, reloads the restored one.
	calls := h.ha.callList()
	if strings.Count(calls, "restart_core") != 1 || strings.Count(calls, "service template.reload") != 2 {
		t.Fatalf("want one restart and template reloaded twice:\n%s", calls)
	}
	h.assertNoLeak()
}

// A refused restart for a change nothing reloaded leaves Core running on
// the previous values: roll back, no second restart, no reload.
func TestRefusedRestartWithNothingReloadedDoesNotRestartAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.ha.restartErr = &ha.StatusError{Path: "/core/api/services/homeassistant/restart", Code: 500}
	h.connect.set("i5", "homeassistant notify", 2, map[string]string{"notify_key": "SENTINEL-notify-refused"})
	sentinels = append(sentinels, "SENTINEL-notify-refused")
	h.ha.reset()
	h.sync()
	if got := h.read("secrets.yaml")["notify_key"]; got != sNotif || h.engine.st.HeldBack == "" {
		t.Fatalf("not rolled back and held: %v", got)
	}
	if calls := h.ha.callList(); strings.Count(calls, "restart_core") != 1 || strings.Contains(calls, ".reload") {
		t.Fatalf("calls:\n%s", calls)
	}
	h.assertNoLeak()
}

// refresh already checked the files; the guarded restart does not check
// them again.
func TestRestartChecksTheConfigOnce(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	h.ha.reset()
	h.sync()
	if calls := h.ha.callList(); strings.Count(calls, "check_config") != 1 || !strings.Contains(calls, "restart_core") {
		t.Fatalf("want one check and a restart:\n%s", calls)
	}
}

// A stop of this add-on during the guarded restart leaves the change
// pending, unrolled-back, for the next start to finish.
func TestStopDuringRestartKeepsTheChangePending(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.ha.onWaitHealthy = cancel
	h.ha.healthyBack = false
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	h.ha.reset()
	h.engine.SyncOnce(ctx)
	if got := h.read("secrets.yaml")["xiaomi_fan_token"]; got != sFan2 {
		t.Fatalf("rolled back on a stop: %v", got)
	}
	p := h.engine.st.Pending
	if p == nil || p.Stage != "all" || h.engine.st.HeldBack != "" {
		t.Fatalf("pending %+v, held %q", p, h.engine.st.HeldBack)
	}
	if n := strings.Count(h.ha.callList(), "restart_core"); n != 1 {
		t.Fatalf("%d restarts, want 1:\n%s", n, h.ha.callList())
	}

	h.ha.onWaitHealthy, h.ha.healthyBack = nil, true
	h.ha.reset()
	h.sync()
	if h.engine.st.Pending != nil || !strings.Contains(h.ha.callList(), "event onepassword_secrets_changed") {
		t.Fatalf("not resumed: pending %+v, calls:\n%s", h.engine.st.Pending, h.ha.callList())
	}
	h.assertNoLeak()
}

func TestInterruptedRefreshResumes(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.engine.cfg.SupervisorSecretsDelay = time.Hour
	h.connect.set("i2", "homeassistant mqtt", 2, map[string]string{"mqtt_password": "SENTINEL-mqtt-3"})
	sentinels = append(sentinels, "SENTINEL-mqtt-3")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	h.engine.SyncOnce(ctx)
	if h.engine.st.Pending == nil || h.engine.st.Pending.Stage != "addons" {
		t.Fatalf("pending not kept: %+v", h.engine.st.Pending)
	}
	if strings.Contains(h.ha.callList(), "restart_addon core_mosquitto") {
		t.Fatal("restarted before the delay")
	}
	// A fresh engine on the same /data, as after an add-on restart.
	h.ha.reset()
	e2, err := New(Config{
		Options: h.engine.cfg.Options, SelfSlug: "self_slug", Root: h.root,
		StatePath: h.engine.cfg.StatePath, KeyPath: h.engine.cfg.KeyPath, ActivityPath: h.engine.cfg.ActivityPath,
		PreviousDir: h.engine.cfg.PreviousDir, SupervisorSecretsDelay: time.Millisecond,
		RestartDownTimeout: time.Second, RestartUpTimeout: time.Second,
	}, h.connect, h.ha, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = e2
	h.sync()
	if !strings.Contains(h.ha.callList(), "restart_addon core_mosquitto") || h.engine.st.Pending != nil {
		t.Fatalf("not resumed: pending %+v calls:\n%s", h.engine.st.Pending, h.ha.callList())
	}
	h.assertNoLeak()
}

func TestOutsideRestartClearsPending(t *testing.T) {
	h := newHarness(t, func(o *options.Options) { o.CoreRestart = "notify" })
	h.sync()
	h.connect.set("i1", "homeassistant fan", 2, map[string]string{"xiaomi_fan_token": sFan2})
	if st := h.sync(); len(st.RestartPending) == 0 {
		t.Fatal("no restart pending")
	}
	h.ha.coreRestarted = true
	h.engine.publishedAt = time.Now().Add(-time.Minute)
	if st := h.sync(); len(st.RestartPending) != 0 {
		t.Fatalf("pending after an outside restart: %v", st.RestartPending)
	}
}

func TestFirstSyncIsKicked(t *testing.T) {
	h := newHarness(t, nil)
	h.connect.needsKick = true
	st := h.sync()
	if st.State == StateStarting || h.read("secrets.yaml")["mqtt_password"] != sMQTT {
		t.Fatalf("Connect was never asked with the token: %s %q", st.State, st.Headline)
	}
}

func TestStartDismissesAnEarlierErrorNotice(t *testing.T) {
	h := newHarness(t, nil)
	h.sync()
	h.sync()
	h.ha.mu.Lock()
	calls := strings.Join(h.ha.calls, "\n")
	h.ha.mu.Unlock()
	if n := strings.Count(calls, "dismiss "+notifyError); n != 1 {
		t.Fatalf("error notice dismissed %d times on a healthy start, want 1:\n%s", n, calls)
	}
}

func TestChangeTitle(t *testing.T) {
	job := func(added, changed, removed []string) *fileJob {
		return &fileJob{plan: render.Plan{Added: added, Changed: changed, Removed: removed}}
	}
	for _, tc := range []struct {
		jobs []*fileJob
		want string
	}{
		{[]*fileJob{job([]string{"a", "b"}, nil, nil)}, "Added 2 keys"},
		{[]*fileJob{job(nil, nil, []string{"a"}), job(nil, nil, []string{"a"})}, "Removed 1 key"},
		{[]*fileJob{job([]string{"a"}, nil, nil), job(nil, []string{"a"}, nil), job(nil, nil, []string{"b"})}, "Changed 1 key, removed 1 key"},
		{[]*fileJob{job([]string{"a"}, nil, nil), job(nil, nil, []string{"a"})}, "Added 1 key"},
		{[]*fileJob{job(nil, nil, nil)}, "Updated the secrets files"},
	} {
		if got := changeTitle(tc.jobs); got != tc.want {
			t.Errorf("changeTitle = %q, want %q", got, tc.want)
		}
	}
}
