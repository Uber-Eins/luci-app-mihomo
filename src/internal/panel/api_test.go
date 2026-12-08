package panel_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camellia/luci-app-mihomo/internal/panel"
)

type fakeService struct {
	mu      sync.Mutex
	running bool
	actions []string
	errors  map[string]error
}

func (service *fakeService) Running(context.Context) (bool, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.running, nil
}

func (service *fakeService) Action(_ context.Context, action string) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.actions = append(service.actions, action)
	if err := service.errors[action]; err != nil {
		return err
	}
	switch action {
	case "start", "restart":
		service.running = true
	case "stop":
		service.running = false
	}
	return nil
}

func (service *fakeService) Actions() []string {
	service.mu.Lock()
	defer service.mu.Unlock()
	return append([]string(nil), service.actions...)
}

type apiFixture struct {
	t       *testing.T
	dir     string
	opts    panel.Options
	app     *panel.App
	server  *httptest.Server
	service *fakeService
}

func newAPIFixture(t *testing.T, configure func(*panel.Options, *fakeService)) *apiFixture {
	t.Helper()
	directory := t.TempDir()
	service := &fakeService{errors: make(map[string]error)}
	opts := panel.DefaultOptions()
	opts.ConfigDir = directory
	opts.ConfigFile = filepath.Join(directory, "config.yaml")
	opts.StatsPath = filepath.Join(directory, "statistics.db")
	opts.RuntimeDir = filepath.Join(directory, "run")
	opts.ManagerSocket = filepath.Join(opts.RuntimeDir, "manager.sock")
	opts.ControllerSocket = filepath.Join(directory, "missing-mihomo.sock")
	opts.Logger = log.New(io.Discard, "", 0)
	opts.Service = service
	opts.Validate = func(context.Context, string) error { return nil }
	opts.HealthCheck = func(context.Context) error { return nil }
	if configure != nil {
		configure(&opts, service)
	}
	app, err := panel.New(opts)
	if err != nil {
		t.Fatalf("create panel: %v", err)
	}
	server := httptest.NewServer(app.Handler())
	fixture := &apiFixture{t: t, dir: directory, opts: opts, app: app, server: server, service: service}
	t.Cleanup(func() {
		server.Close()
		if err := app.Close(); err != nil {
			t.Errorf("close panel: %v", err)
		}
	})
	return fixture
}

func (fixture *apiFixture) request(method, path string, body interface{}) (int, map[string]interface{}) {
	fixture.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			fixture.t.Fatalf("encode API request: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, fixture.server.URL+path, reader)
	if err != nil {
		fixture.t.Fatalf("create API request: %v", err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := fixture.server.Client().Do(request)
	if err != nil {
		fixture.t.Fatalf("call API: %v", err)
	}
	defer response.Body.Close()
	var envelope map[string]interface{}
	if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
		fixture.t.Fatalf("decode API response (%s): %v", path, err)
	}
	return response.StatusCode, envelope
}

func dataObject(t *testing.T, envelope map[string]interface{}) map[string]interface{} {
	t.Helper()
	if envelope["ok"] != true {
		t.Fatalf("API returned an error: %#v", envelope)
	}
	data, ok := envelope["data"].(map[string]interface{})
	if !ok {
		t.Fatalf("API data is not an object: %#v", envelope["data"])
	}
	return data
}

func errorCode(t *testing.T, envelope map[string]interface{}) string {
	t.Helper()
	errorObject, ok := envelope["error"].(map[string]interface{})
	if !ok {
		t.Fatalf("API error is not an object: %#v", envelope)
	}
	return fmt.Sprint(errorObject["code"])
}

func TestConfigurationAPIRejectsInvalidCandidatesWithoutTouchingFormalFiles(t *testing.T) {
	fixture := newAPIFixture(t, func(opts *panel.Options, _ *fakeService) {
		opts.Validate = func(_ context.Context, candidate string) error {
			content, err := os.ReadFile(candidate)
			if err != nil {
				return err
			}
			if strings.Contains(string(content), "reject-me") {
				return errors.New("test validator rejected reject-me")
			}
			return nil
		}
	})
	_, getEnvelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	configuration := dataObject(t, getEnvelope)
	configBefore, _ := os.ReadFile(fixture.opts.ConfigFile)

	status, invalidYAML := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "mixed-port: [\n", "revision": configuration["revision"],
	})
	if status != http.StatusUnprocessableEntity || errorCode(t, invalidYAML) != "invalid_yaml" {
		t.Fatalf("unexpected invalid-YAML response: status=%d body=%#v", status, invalidYAML)
	}

	status, rejected := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "mixed-port: 7890\nmarker: reject-me\n", "revision": configuration["revision"],
	})
	if status != http.StatusUnprocessableEntity || errorCode(t, rejected) != "mihomo_validation_failed" {
		t.Fatalf("unexpected validator response: status=%d body=%#v", status, rejected)
	}
	configAfter, _ := os.ReadFile(fixture.opts.ConfigFile)
	if !bytes.Equal(configBefore, configAfter) {
		t.Fatal("an invalid candidate changed the configuration file")
	}
	if len(fixture.service.Actions()) != 0 {
		t.Fatalf("validation failure triggered service actions: %v", fixture.service.Actions())
	}
}

func TestConfigurationAPIAppliesAtomicallyAndPreservesStoppedState(t *testing.T) {
	fixture := newAPIFixture(t, nil)
	_, getEnvelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	configuration := dataObject(t, getEnvelope)
	content := "mixed-port: 8899\nexternal-controller-unix: /tmp/untrusted.sock\nmode: global\n"
	status, appliedEnvelope := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": content, "revision": configuration["revision"],
	})
	if status != http.StatusOK {
		t.Fatalf("apply failed: status=%d body=%#v", status, appliedEnvelope)
	}
	applied := dataObject(t, appliedEnvelope)
	if applied["serviceWasRunning"] != false || applied["serviceReloaded"] != false {
		t.Fatalf("stopped state was not preserved: %#v", applied)
	}
	if len(fixture.service.Actions()) != 0 {
		t.Fatalf("stopped Mihomo received service actions: %v", fixture.service.Actions())
	}
	onDisk, _ := os.ReadFile(fixture.opts.ConfigFile)
	if !strings.Contains(string(onDisk), "external-controller-unix: /run/mihomo/mihomo.sock") || strings.Contains(string(onDisk), "/tmp/untrusted.sock") {
		t.Fatalf("configuration does not enforce the controller socket:\n%s", onDisk)
	}
	status, stale := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "mixed-port: 9999\n", "revision": configuration["revision"],
	})
	if status != http.StatusConflict || errorCode(t, stale) != "revision_conflict" {
		t.Fatalf("stale update was not rejected: status=%d body=%#v", status, stale)
	}

	// Applying configuration that already specifies the exact controller socket once
	// must preserve comments and custom formatting verbatim.
	verbatim := "# user comment\nmixed-port: 8899\n\nexternal-controller-unix: /run/mihomo/mihomo.sock\nmode: rule\n"
	status, verbatimEnvelope := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": verbatim, "revision": applied["revision"],
	})
	if status != http.StatusOK {
		t.Fatalf("verbatim apply failed: status=%d body=%#v", status, verbatimEnvelope)
	}
	onDiskVerbatim, _ := os.ReadFile(fixture.opts.ConfigFile)
	if string(onDiskVerbatim) != verbatim {
		t.Fatalf("verbatim formatting was modified:\ngot:\n%s\nwant:\n%s", onDiskVerbatim, verbatim)
	}

	// Duplicate controller keys must be collapsed to a single enforced socket entry.
	verbatimApplied := dataObject(t, verbatimEnvelope)
	duplicated := "mixed-port: 7890\nexternal-controller-unix: /run/mihomo/mihomo.sock\nmode: rule\nexternal-controller-unix: /tmp/second.sock\n"
	status, dupEnvelope := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": duplicated, "revision": verbatimApplied["revision"],
	})
	if status != http.StatusOK {
		t.Fatalf("duplicate key apply failed: status=%d body=%#v", status, dupEnvelope)
	}
	onDiskDup, _ := os.ReadFile(fixture.opts.ConfigFile)
	if strings.Count(string(onDiskDup), "external-controller-unix:") != 1 || strings.Contains(string(onDiskDup), "/tmp/second.sock") {
		t.Fatalf("duplicate controller keys were not normalized:\n%s", onDiskDup)
	}
}

func TestConfigurationAPIAdoptsExistingConfigAndEnablesUnixController(t *testing.T) {
	legacy := "mixed-port: 7890\nsecret: keep-this-secret\nmode: rule\n"
	fixture := newAPIFixture(t, func(opts *panel.Options, _ *fakeService) {
		if err := os.WriteFile(opts.ConfigFile, []byte(legacy), 0o600); err != nil {
			t.Fatalf("seed existing Mihomo configuration: %v", err)
		}
	})

	status, envelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	configuration := dataObject(t, envelope)
	if status != http.StatusOK {
		t.Fatalf("read adopted configuration: status=%d body=%#v", status, envelope)
	}
	content := fmt.Sprint(configuration["content"])
	if !strings.Contains(content, "external-controller-unix: /run/mihomo/mihomo.sock") || !strings.Contains(content, "secret: keep-this-secret") {
		t.Fatalf("reconciled configuration is incomplete:\n%s", content)
	}
	if len(fixture.service.Actions()) != 0 {
		t.Fatalf("stopped Mihomo received service actions during reconciliation: %v", fixture.service.Actions())
	}
}

func TestConfigurationAPIPreservesEmojiAndUnicodeWhenEnforcingSocket(t *testing.T) {
	// 1. Existing config without external-controller-unix must keep literal emoji on reconcile.
	legacy := "mixed-port: 7890\n# 节点配置\nproxy-groups:\n  - name: 🚀 节点选择\n    proxies:\n      - 🇭🇰 香港\n      - 🇯🇵 日本\n"
	fixture := newAPIFixture(t, func(opts *panel.Options, _ *fakeService) {
		if err := os.WriteFile(opts.ConfigFile, []byte(legacy), 0o600); err != nil {
			t.Fatalf("seed emoji configuration: %v", err)
		}
	})
	_, getEnvelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	got := fmt.Sprint(dataObject(t, getEnvelope)["content"])
	for _, want := range []string{"🚀 节点选择", "🇭🇰 香港", "🇯🇵 日本", "# 节点配置", "external-controller-unix: /run/mihomo/mihomo.sock"} {
		if !strings.Contains(got, want) {
			t.Fatalf("reconciled config missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `\U000`) || strings.Contains(got, `\u`) {
		t.Fatalf("reconciled config escaped Unicode characters:\n%s", got)
	}

	// 2. Applying config with wrong external-controller-unix must replace only that line.
	rev := dataObject(t, getEnvelope)["revision"]
	wrongSocket := "mixed-port: 7890\nexternal-controller-unix: /tmp/untrusted.sock\nproxy-groups:\n  - name: 🚀 节点选择\n    proxies:\n      - 🇭🇰 香港\n"
	status, applyEnvelope := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": wrongSocket, "revision": rev,
	})
	if status != http.StatusOK {
		t.Fatalf("apply emoji config failed: status=%d body=%#v", status, applyEnvelope)
	}
	onDisk, _ := os.ReadFile(fixture.opts.ConfigFile)
	if !strings.Contains(string(onDisk), "🚀 节点选择") || !strings.Contains(string(onDisk), "🇭🇰 香港") || strings.Contains(string(onDisk), `\U000`) {
		t.Fatalf("applied config escaped or dropped emoji:\n%s", onDisk)
	}
	if !strings.Contains(string(onDisk), "external-controller-unix: /run/mihomo/mihomo.sock") || strings.Contains(string(onDisk), "/tmp/untrusted.sock") {
		t.Fatalf("applied config did not enforce controller socket:\n%s", onDisk)
	}

	// 3. Duplicate controller keys with emoji must collapse cleanly without escaping Unicode.
	rev2 := dataObject(t, applyEnvelope)["revision"]
	dupSocket := "mixed-port: 7890\nexternal-controller-unix: /tmp/first.sock\nproxy-groups:\n  - name: 🇯🇵 日本\nexternal-controller-unix: /tmp/second.sock\n"
	status, dupEnvelope := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": dupSocket, "revision": rev2,
	})
	if status != http.StatusOK {
		t.Fatalf("apply duplicate-socket emoji config failed: status=%d body=%#v", status, dupEnvelope)
	}
	onDiskDup, _ := os.ReadFile(fixture.opts.ConfigFile)
	if strings.Count(string(onDiskDup), "external-controller-unix:") != 1 || !strings.Contains(string(onDiskDup), "🇯🇵 日本") || strings.Contains(string(onDiskDup), `\U000`) {
		t.Fatalf("duplicate socket patch corrupted emoji or controller key:\n%s", onDiskDup)
	}

	// 4. Unpatchable flow-style root mapping missing the socket must be rejected instead of re-encoding.
	rev3 := dataObject(t, dupEnvelope)["revision"]
	status, flowErr := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "{mixed-port: 7890}\n", "revision": rev3,
	})
	if status != http.StatusUnprocessableEntity || errorCode(t, flowErr) != "invalid_yaml" {
		t.Fatalf("expected unpatchable flow-style config to be rejected with 422 invalid_yaml, got status=%d body=%#v", status, flowErr)
	}
}

func TestRemovedEndpointsReturnNotFound(t *testing.T) {
	fixture := newAPIFixture(t, nil)
	for _, endpoint := range []struct {
		method string
		path   string
		body   interface{}
	}{
		{http.MethodPost, "/api/overrides/get", map[string]interface{}{}},
		{http.MethodGet, "/api/health", nil},
		{http.MethodGet, "/api/status", nil},
	} {
		status, envelope := fixture.request(endpoint.method, endpoint.path, endpoint.body)
		if status != http.StatusNotFound || errorCode(t, envelope) != "not_found" {
			t.Fatalf("expected removed endpoint %s %s to return 404 not_found, got status=%d body=%#v", endpoint.method, endpoint.path, status, envelope)
		}
	}
}

func TestConfigurationAPIRollsBackWhenReloadHealthCheckFails(t *testing.T) {
	fixture := newAPIFixture(t, func(opts *panel.Options, service *fakeService) {
		service.running = true
		opts.HealthTimeout = 30 * time.Millisecond
		opts.HealthCheck = func(context.Context) error { return errors.New("controller unhealthy") }
	})
	_, getEnvelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	configuration := dataObject(t, getEnvelope)
	configBefore, _ := os.ReadFile(fixture.opts.ConfigFile)
	status, failed := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "mixed-port: 9000\n", "revision": configuration["revision"],
	})
	if status != http.StatusBadGateway || errorCode(t, failed) != "reload_rolled_back" {
		t.Fatalf("unexpected rollback response: status=%d body=%#v", status, failed)
	}
	configAfter, _ := os.ReadFile(fixture.opts.ConfigFile)
	if !bytes.Equal(configBefore, configAfter) {
		t.Fatal("configuration file was not restored after an unhealthy reload")
	}
	if got := fmt.Sprint(fixture.service.Actions()); got != "[reload restart]" {
		t.Fatalf("unexpected rollback service sequence: %s", got)
	}
}

func TestServiceAndPublicIPAPIsExposeOnlyUserActions(t *testing.T) {
	var ipipCalled atomic.Bool
	var ipsbCalled atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Host {
		case "ipip.invalid":
			ipipCalled.Store(true)
			_, _ = io.WriteString(response, `{"ret":"ok","data":{"ip":"203.0.113.8","location":["中国","福建","福州","电信"]}}`)
		case "ipsb.invalid":
			ipsbCalled.Store(true)
			_, _ = io.WriteString(response, `{"ip":"2001:db8::8","country":"United States","organization":"Example Networks Inc"}`)
		default:
			t.Errorf("network information request did not retain destination host: %s", request.URL.String())
			http.Error(response, "unexpected destination", http.StatusBadRequest)
		}
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse fake proxy URL: %v", err)
	}
	_, port, err := net.SplitHostPort(proxyURL.Host)
	if err != nil {
		t.Fatalf("parse fake proxy port: %v", err)
	}
	fixture := newAPIFixture(t, func(opts *panel.Options, _ *fakeService) {
		opts.IPIPURL = "http://ipip.invalid/json"
		opts.IPSBURL = "http://ipsb.invalid/geoip"
	})
	_, configEnvelope := fixture.request(http.MethodPost, "/api/config/get", map[string]interface{}{})
	configuration := dataObject(t, configEnvelope)
	status, configApply := fixture.request(http.MethodPost, "/api/config/apply", map[string]interface{}{
		"content": "mixed-port: " + port + "\n", "revision": configuration["revision"],
	})
	if status != http.StatusOK {
		t.Fatalf("configure fake Mihomo proxy: status=%d body=%#v", status, configApply)
	}
	status, invalid := fixture.request(http.MethodPost, "/api/service/action", map[string]interface{}{"action": "enable"})
	if status != http.StatusBadRequest || errorCode(t, invalid) != "invalid_service_action" {
		t.Fatalf("unsupported service action was accepted: status=%d body=%#v", status, invalid)
	}
	status, startedEnvelope := fixture.request(http.MethodPost, "/api/service/action", map[string]interface{}{"action": "start"})
	if status != http.StatusOK || dataObject(t, startedEnvelope)["running"] != true {
		t.Fatalf("start action failed: status=%d body=%#v", status, startedEnvelope)
	}
	status, ipEnvelope := fixture.request(http.MethodPost, "/api/public-ip", map[string]interface{}{})
	information := dataObject(t, ipEnvelope)
	ipip, ipipOK := information["ipip"].(map[string]interface{})
	ipsb, ipsbOK := information["ipsb"].(map[string]interface{})
	if status != http.StatusOK || !ipipOK || !ipsbOK ||
		ipip["address"] != "203.0.113.8" || ipip["summary"] != "中国 福建 福州 电信" ||
		ipsb["address"] != "2001:db8::8" || ipsb["summary"] != "United States Example Networks Inc" ||
		!ipipCalled.Load() || !ipsbCalled.Load() {
		t.Fatalf("network information API did not return both proxied sources: status=%d body=%#v ipip=%v ipsb=%v", status, ipEnvelope, ipipCalled.Load(), ipsbCalled.Load())
	}
}

func TestOverviewRealtimeRulesAndLogsAPIsPersistUserHistoryAcrossRestart(t *testing.T) {
	directory := t.TempDir()
	socketPath := filepath.Join(directory, "mihomo.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on fake Mihomo socket: %v", err)
	}
	var connectionCalls atomic.Uint64
	var logCalls atomic.Uint64
	var unexpectedAuthorization atomic.Uint64
	fakeMihomo := &http.Server{Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "" {
			unexpectedAuthorization.Add(1)
			http.Error(response, "Unix socket requests must not rely on controller authorization", http.StatusBadRequest)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/connections":
			call := connectionCalls.Add(1)
			if call == 1 {
				_, _ = io.WriteString(response, `{"downloadTotal":100,"uploadTotal":50,"connections":[{"id":"visible-connection","metadata":{"network":"tcp","sourceIP":"192.0.2.4","sourcePort":"5000","destinationIP":"198.51.100.2","destinationPort":"443","host":"example.org","process":"browser"},"upload":50,"download":100,"chains":["Proxy A","Group A"],"rule":"DOMAIN","rulePayload":"example.org"}]}`)
			} else {
				_, _ = io.WriteString(response, fmt.Sprintf(`{"downloadTotal":%d,"uploadTotal":%d,"connections":[]}`, 100+call*20, 50+call*10))
			}
		case "/version":
			_, _ = io.WriteString(response, `{"version":"test-mihomo"}`)
		case "/rules":
			_, _ = io.WriteString(response, `{"rules":[{"type":"RuleSet","payload":"REJECT-domain","proxy":"REJECT","extra":{"hitCount":9428}}]}`)
		case "/traffic":
			_, _ = io.WriteString(response, `{"up":1024,"down":2048,"upTotal":51200,"downTotal":102400}`+"\n")
		case "/memory":
			_, _ = io.WriteString(response, `{"inuse":1048576}`+"\n")
		case "/logs":
			call := logCalls.Add(1)
			_, _ = io.WriteString(response, fmt.Sprintf(`{"type":"info","payload":"user-visible fake log %d"}`, call)+"\n")
		default:
			http.NotFound(response, request)
		}
	})}
	go func() { _ = fakeMihomo.Serve(listener) }()
	defer fakeMihomo.Close()

	service := &fakeService{running: true, errors: make(map[string]error)}
	opts := panel.DefaultOptions()
	opts.ConfigDir = directory
	opts.ConfigFile = filepath.Join(directory, "config.yaml")
	opts.StatsPath = filepath.Join(directory, "statistics.db")
	opts.RuntimeDir = filepath.Join(directory, "run")
	opts.ManagerSocket = filepath.Join(opts.RuntimeDir, "manager.sock")
	opts.ControllerSocket = socketPath
	opts.ConnectionInterval = 20 * time.Millisecond
	opts.Logger = log.New(io.Discard, "", 0)
	opts.Service = service
	opts.Validate = func(context.Context, string) error { return nil }
	opts.HealthCheck = func(context.Context) error { return nil }
	configuration := "mixed-port: 7890\nsecret: test-secret\nexternal-controller-unix: /run/mihomo/mihomo.sock\n"
	if err := os.WriteFile(opts.ConfigFile, []byte(configuration), 0o600); err != nil {
		t.Fatalf("seed authenticated configuration: %v", err)
	}

	app, err := panel.New(opts)
	if err != nil {
		t.Fatalf("create collecting panel: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.Start(ctx)
	server := httptest.NewServer(app.Handler())
	fixture := &apiFixture{t: t, dir: directory, opts: opts, app: app, server: server, service: service}

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, historyEnvelope := fixture.request(http.MethodGet, "/api/history?range=1h&dimension=destination&limit=10", nil)
		history := dataObject(t, historyEnvelope)
		aggregates, _ := history["aggregates"].([]interface{})
		_, logsEnvelope := fixture.request(http.MethodGet, "/api/logs?cursor=0&limit=50&q=user-visible", nil)
		logs := dataObject(t, logsEnvelope)
		entries, _ := logs["entries"].([]interface{})
		_, realtimeEnvelope := fixture.request(http.MethodGet, "/api/realtime", nil)
		realtime := dataObject(t, realtimeEnvelope)
		_, rulesEnvelope := fixture.request(http.MethodGet, "/api/rules?limit=40", nil)
		rules, _ := dataObject(t, rulesEnvelope)["rules"].([]interface{})
		if len(aggregates) > 0 && len(entries) > 0 && len(rules) > 0 && realtime["downloadSpeed"] == float64(2048) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("collector data did not become visible: history=%#v logs=%#v realtime=%#v rules=%#v", history, logs, realtime, rules)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, overviewEnvelope := fixture.request(http.MethodGet, "/api/overview", nil)
	overview := dataObject(t, overviewEnvelope)
	if overview["serviceRunning"] != true {
		t.Fatalf("overview did not expose running state: %#v", overview)
	}
	current, currentOK := overview["current"].(map[string]interface{})
	if !currentOK {
		t.Fatalf("overview did not expose controller state: %#v", overview)
	}
	for _, heavyField := range []string{"connections", "providers", "rules"} {
		if _, included := current[heavyField]; included {
			t.Fatalf("lightweight overview unexpectedly included %s: %#v", heavyField, overview)
		}
	}
	_, realtimeEnvelope := fixture.request(http.MethodGet, "/api/realtime", nil)
	realtime := dataObject(t, realtimeEnvelope)
	if realtime["downloadSpeed"] != float64(2048) || realtime["uploadSpeed"] != float64(1024) ||
		realtime["downloadTotal"] != float64(102400) || realtime["uploadTotal"] != float64(51200) {
		t.Fatalf("real-time API did not expose the compact traffic stream: %#v", realtime)
	}
	for _, heavyField := range []string{"connections", "providers", "rules"} {
		if _, included := realtime[heavyField]; included {
			t.Fatalf("real-time API unexpectedly included %s: %#v", heavyField, realtime)
		}
	}
	_, rulesEnvelope := fixture.request(http.MethodGet, "/api/rules?limit=40", nil)
	rules, _ := dataObject(t, rulesEnvelope)["rules"].([]interface{})
	if len(rules) != 1 || !strings.Contains(fmt.Sprint(rules[0]), "REJECT-domain") || !strings.Contains(fmt.Sprint(rules[0]), "9428") {
		t.Fatalf("rule hit API did not expose chart data: %#v", rules)
	}

	server.Close()
	cancel()
	if err := app.Close(); err != nil {
		t.Fatalf("close collecting panel: %v", err)
	}

	restarted, err := panel.New(opts)
	if err != nil {
		t.Fatalf("restart panel: %v", err)
	}
	restartedServer := httptest.NewServer(restarted.Handler())
	restartedFixture := &apiFixture{t: t, dir: directory, opts: opts, app: restarted, server: restartedServer, service: service}
	_, persistedEnvelope := restartedFixture.request(http.MethodGet, "/api/history?range=1h&dimension=destination&limit=10", nil)
	persisted := dataObject(t, persistedEnvelope)
	aggregates, _ := persisted["aggregates"].([]interface{})
	if len(aggregates) == 0 || !strings.Contains(fmt.Sprint(aggregates[0]), "example.org") {
		t.Fatalf("connection history did not survive restart: %#v", persisted)
	}
	status, missingDimension := restartedFixture.request(http.MethodGet, "/api/history?range=1h", nil)
	if status != http.StatusBadRequest || errorCode(t, missingDimension) != "invalid_dimension" {
		t.Fatalf("expected /api/history without dimension to return 400 invalid_dimension, got status=%d body=%#v", status, missingDimension)
	}
	if headers := unexpectedAuthorization.Load(); headers != 0 {
		t.Fatalf("Mihomo Unix socket requests sent an inapplicable Authorization header %d times", headers)
	}
	restartedServer.Close()
	if err := restarted.Close(); err != nil {
		t.Fatalf("close restarted panel: %v", err)
	}
}
