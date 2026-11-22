package v1

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"github.com/usememos/memos/internal/profile"
	"gopkg.in/yaml.v3"
)

func TestDecodeStrictJSONBodyRejectsUnknownFields(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}

	var got payload
	err := decodeStrictJSONBody(strings.NewReader(`{"name":"ok","extra":1}`), &got)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestFilterSubscriptionContentKeepsClashYAMLRules(t *testing.T) {
	payload := []byte(`
proxies:
  - name: 香港 01
    type: socks5
    server: 127.0.0.1
    port: 1080
  - name: Japan 01
    type: socks5
    server: 127.0.0.2
    port: 1080
proxy-groups:
  - name: 自动选择
    type: url-test
    proxies:
      - 香港 01
      - Japan 01
rules:
  - MATCH,自动选择
`)

	filtered, err := prepareClashSubscriptionContent(payload, "自动选择", "香港")
	if err != nil {
		t.Fatalf("filter subscription content: %v", err)
	}
	if got := string(filtered); !strings.Contains(got, "rules:") || !strings.Contains(got, "MATCH,自动选择") {
		t.Fatalf("unexpected filtered content: %q", got)
	}
	if !strings.Contains(string(filtered), "name: Japan 01") {
		t.Fatalf("non-auto node must remain in the config: %q", filtered)
	}
	if !strings.Contains(string(filtered), "- 香港 01") || strings.Contains(string(filtered), "- Japan 01\nrules:") {
		t.Fatalf("unexpected auto proxy group: %q", filtered)
	}
}

func TestClashSubscriptionFilterRejectsEmptyGroupAfterRemovingDirect(t *testing.T) {
	const payload = `proxies: []
proxy-groups:
- name: "选择出口"
  type: "select"
  proxies:
    - DIRECT
rules:
- MATCH,选择出口
`
	if _, err := prepareClashSubscriptionContent([]byte(payload), "选择出口", "HK"); err == nil {
		t.Fatal("expected an error when removing DIRECT leaves the group empty")
	}
}

func TestClashSubscriptionFilterRejectsNoMatchingNodes(t *testing.T) {
	const payload = `proxies:
- name: JP
proxy-groups:
- name: 选择出口
  type: select
  proxies: [JP, DIRECT]
`
	if _, err := prepareClashSubscriptionContent([]byte(payload), "选择出口", "HK"); err == nil {
		t.Fatal("expected unmatched nodes to be reported even when DIRECT is present")
	}
}

func TestPublicClashSubscriptionGroupFilterAndFilename(t *testing.T) {
	const payload = `# Original profile
proxies:
  - name: HK
  - name: JP
proxy-groups:
  - name: 备用节点
    type: select
    proxies: [HK, JP]
  - name: 工作节点
    type: select
    proxies: [HK, JP, DIRECT, 备用节点]
rules: [ 'GEOIP,CN,DIRECT', 'MATCH,工作节点' ]
`
	for _, tt := range []struct {
		name                 string
		group                *string
		include              string
		wantBackup, wantWork []string
	}{
		{name: "named group", group: stringPointer("工作节点"), include: "HK", wantBackup: []string{"HK", "JP"}, wantWork: []string{"HK", "备用节点"}},
		{name: "multiple named groups", group: stringPointer("工作节点， 备用节点"), include: "HK", wantBackup: []string{"HK"}, wantWork: []string{"HK", "备用节点"}},
		{name: "blank group", group: stringPointer(""), include: "HK"},
		{name: "blank keywords", group: stringPointer("工作节点")},
		{name: "missing group field skips filtering even with old keywords", include: "HK"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			storePath := filepath.Join(dir, "subscriptions.json")
			record := map[string]any{
				"id": "test", "name": "我的订阅", "source_type": "content", "content": payload, "include": tt.include,
			}
			if tt.group != nil {
				record["proxy_group"] = *tt.group
			}
			records, err := json.Marshal([]map[string]any{record})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(storePath, records, 0600); err != nil {
				t.Fatal(err)
			}
			service := &APIV1Service{Profile: &profile.Profile{Data: dir}, clashSubscriptionStore: newClashVergeSubscriptionStore(storePath)}
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
			c.SetParamNames("id")
			c.SetParamValues("test")
			if err := service.getClashVergeSubscriptionConfig(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
			}
			if tt.wantBackup == nil {
				if rec.Body.String() != payload {
					t.Fatalf("unfiltered profile was changed: %s", rec.Body)
				}
			} else {
				var config struct {
					Groups []struct{ Proxies []string } `yaml:"proxy-groups"`
					Rules  []string
				}
				if err := yaml.Unmarshal(rec.Body.Bytes(), &config); err != nil {
					t.Fatal(err)
				}
				if len(config.Groups) != 2 || !reflect.DeepEqual(config.Groups[0].Proxies, tt.wantBackup) ||
					!reflect.DeepEqual(config.Groups[1].Proxies, tt.wantWork) || !reflect.DeepEqual(config.Rules, []string{"GEOIP,CN,DIRECT", "MATCH,工作节点"}) {
					t.Fatalf("unexpected config: %s", rec.Body)
				}
			}
			_, params, err := mime.ParseMediaType(rec.Header().Get(echo.HeaderContentDisposition))
			if err != nil || params["filename"] != "我的订阅.yaml" {
				t.Fatalf("unexpected filename: %v (%v)", params, err)
			}
			if got := rec.Header().Get(echo.HeaderCacheControl); got != "no-store" {
				t.Fatalf("Cache-Control = %q", got)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}

func TestClashSubscriptionRepairsKnownDoHEndpoints(t *testing.T) {
	const profile = `proxies:
- {name: HK, type: http, server: 192.0.2.1, port: 443}
proxy-groups:
- {name: 选择出口, type: select, proxies: [HK, DIRECT]}
rules: ['MATCH,选择出口']
dns:
  respect-rules: true
  default-nameserver: [223.5.5.5]
  nameserver: [https://doh.pub, https://alidns.com/, https://resolver.example, tls://1.1.1.1]
  fallback: ['https://cloudflare-dns.com#RULES', 'https://dns.google?key=value', https://dns.google/custom]
  proxy-server-nameserver: [https://dns.alidns.com]
  direct-nameserver: [https://doh.pub/]
  nameserver-policy:
    '+.example.test': https://alidns.com
    '+.example.org': [https://doh.pub/dns-query, https://dns.google/]
  proxy-server-nameserver-policy:
    '+.proxy.test': https://doh.pub
`
	for _, group := range []string{"", "选择出口"} {
		result, err := loadClashSubscriptionContent(context.Background(), clashSubscriptionSourceContent, "", profile, group, "HK")
		if err != nil {
			t.Fatal(err)
		}
		var config struct{ DNS map[string]any }
		if err := yaml.Unmarshal(result, &config); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"respect-rules":           true,
			"default-nameserver":      []any{"223.5.5.5"},
			"nameserver":              []any{"https://doh.pub/dns-query", "https://dns.alidns.com/dns-query", "https://resolver.example", "tls://1.1.1.1"},
			"fallback":                []any{"https://cloudflare-dns.com/dns-query#RULES", "https://dns.google/dns-query?key=value", "https://dns.google/custom"},
			"proxy-server-nameserver": []any{"https://dns.alidns.com/dns-query"},
			"direct-nameserver":       []any{"https://doh.pub/dns-query"},
			"nameserver-policy": map[string]any{
				"+.example.test": "https://dns.alidns.com/dns-query",
				"+.example.org":  []any{"https://doh.pub/dns-query", "https://dns.google/dns-query"},
			},
			"proxy-server-nameserver-policy": map[string]any{"+.proxy.test": "https://doh.pub/dns-query"},
		}
		if !reflect.DeepEqual(config.DNS, want) {
			t.Fatalf("unexpected DNS configuration for group %q: %#v", group, config.DNS)
		}
	}
}

func TestValidateClashYAMLContentRejectsNonYAMLImports(t *testing.T) {
	if err := validateClashYAMLContent([]byte("vless://id@example.com:443#HK")); err == nil {
		t.Fatal("expected non-yaml import to be rejected")
	}
	if err := validateClashYAMLContent([]byte("proxies: []")); err == nil {
		t.Fatal("expected yaml without proxy-groups to be rejected")
	}
}

func TestContentSubscriptionForcesStaticUpdatePolicy(t *testing.T) {
	autoUpdate := true
	interval := int64(3600)
	request := &upsertClashVergeSubscriptionRequest{
		Name:                  "Static nodes",
		SourceType:            clashSubscriptionSourceContent,
		Content:               "proxies: []\nproxy-groups: []\nrules: []\n",
		AutoUpdate:            &autoUpdate,
		UpdateIntervalSeconds: &interval,
	}

	normalized, err := (&APIV1Service{}).validateAndNormalizeClashVergeSubscriptionInput(context.Background(), request)
	if err != nil {
		t.Fatalf("normalize static subscription: %v", err)
	}
	if *normalized.AutoUpdate || *normalized.UpdateIntervalSeconds != 0 {
		t.Fatalf("static subscription update policy = (%t, %d), want (false, 0)", *normalized.AutoUpdate, *normalized.UpdateIntervalSeconds)
	}
}

func TestClashSubscriptionPermissionErrorUsesSentinel(t *testing.T) {
	if !errors.Is(errClashSubscriptionPermissionDenied, errClashSubscriptionPermissionDenied) {
		t.Fatal("expected sentinel error to match itself")
	}
}

func TestFetchSubscriptionRejectsPrivateTargetBeforeSending(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; _, _ = w.Write([]byte("private data")) }))
	defer target.Close()
	_, err := fetchSubscriptionContent(context.Background(), target.URL)
	if err == nil {
		t.Error("private subscription target was accepted")
	}
	if hits != 0 {
		t.Errorf("private server received %d requests", hits)
	}
}

func TestSubscriptionClientRejectsPrivateRedirect(t *testing.T) {
	client := newSubscriptionHTTPClient()
	defer client.CloseIdleConnections()
	for _, target := range []string{"http://127.0.0.1/private", "http://[::1]/private", "file:///etc/passwd", "http://localhost/private"} {
		request, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.CheckRedirect(request, nil); err == nil {
			t.Errorf("redirect to %s accepted", target)
		}
	}
}

func TestSubscriptionClientRejectsPrivateConnection(t *testing.T) {
	client := newSubscriptionHTTPClient()
	defer client.CloseIdleConnections()
	transport := client.Transport.(*http.Transport)
	if conn, err := transport.DialContext(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		conn.Close()
		t.Fatal("private connection accepted")
	}
}

func TestSubscriptionRejectsNonPublicAddresses(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "::", "224.0.0.1", "ff02::1", "100.64.0.1", "198.18.0.1", "::ffff:127.0.0.1"} {
		t.Run(host, func(t *testing.T) {
			if !isPrivateIP(net.ParseIP(host)) {
				t.Fatalf("non-public address %s allowed", host)
			}
		})
	}
}

const brokenClashSubscription = `proxies:
- {name: HK, type: http, server: 192.0.2.1, port: 8080}
- {name: HK, type: http, server: 192.0.2.1, port: 8080}
- {name: JP, type: socks5, server: 192.0.2.2, port: 1080}
proxy-groups:
- {name: 选择出口, type: select, proxies: [HK, 已下线, DIRECT]}
- {name: 备用, type: select, proxies: [选择出口, JP]}
rules: ['MATCH,选择出口']
dns:
  enable: true
  default-nameserver: [223.5.5.5]
  nameserver: [https://doh.pub]
`

func TestClashSubscriptionRepairsDuplicatesAndStaleMembers(t *testing.T) {
	for _, group := range []string{"", "备用"} {
		t.Run("filter="+group, func(t *testing.T) {
			result, err := prepareClashSubscriptionContent([]byte(brokenClashSubscription), group, "JP")
			if err != nil {
				t.Fatal(err)
			}
			var config struct {
				Proxies []struct{ Name string }
				Groups  []struct{ Proxies []string } `yaml:"proxy-groups"`
				Rules   []string
				DNS     struct{ Nameserver []string }
			}
			if err := yaml.Unmarshal(result, &config); err != nil {
				t.Fatal(err)
			}
			if len(config.Proxies) != 2 || config.Proxies[0].Name != "HK" || config.Proxies[1].Name != "JP" ||
				len(config.Groups) != 2 || !reflect.DeepEqual(config.Groups[0].Proxies, []string{"HK", "DIRECT"}) ||
				!reflect.DeepEqual(config.Groups[1].Proxies, []string{"选择出口", "JP"}) ||
				!reflect.DeepEqual(config.Rules, []string{"MATCH,选择出口"}) ||
				!reflect.DeepEqual(config.DNS.Nameserver, []string{"https://doh.pub/dns-query"}) {
				t.Fatalf("unexpected repaired configuration:\n%s", result)
			}
			again, err := prepareClashSubscriptionContent(result, group, "JP")
			if err != nil || string(again) != string(result) {
				t.Fatalf("second preparation changed the output: %v\n%s", err, again)
			}
		})
	}
}

func TestClashSubscriptionKeepsLastGoodConfigWhenRepairIsUnsafe(t *testing.T) {
	for _, tt := range []struct{ name, content, wantError string }{
		{"conflicting proxy", strings.Replace(brokenClashSubscription, "server: 192.0.2.1, port: 8080}\n- {name: JP", "server: 192.0.2.1, port: 8081}\n- {name: JP", 1), "duplicate proxy"},
		{"stale without a usable alternative", strings.Replace(brokenClashSubscription, "[HK, 已下线, DIRECT]", "[已下线, DIRECT]", 1), "选择出口"},
		{"stale member in a proxy chain", strings.Replace(brokenClashSubscription, "选择出口, type: select", "选择出口, type: relay", 1), "选择出口"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			subscriptions := newClashVergeSubscriptionStore(filepath.Join(dir, "subscriptions.json"))
			service := &APIV1Service{Profile: &profile.Profile{Data: dir}, clashSubscriptionStore: subscriptions}
			// A static source makes the scheduled refresh deterministic without an external endpoint.
			item, err := subscriptions.Create(1, "测试", clashSubscriptionSourceContent, "", tt.content, "", "", true, 60)
			if err != nil {
				t.Fatal(err)
			}
			const lastGood = "proxies: [{name: Saved, type: http, server: 192.0.2.1, port: 8080}]\n"
			if err := service.writeClashSubscriptionCache(item.ID, []byte(lastGood)); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
			c.SetParamNames("id")
			c.SetParamValues(item.ID)
			if err := service.getClashVergeSubscriptionConfig(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || rec.Header().Get("X-Memos-Subscription-Stale") != "true" || rec.Body.String() != lastGood {
				t.Fatalf("expected the last known good config, got status %d, stale=%q and body %q", rec.Code, rec.Header().Get("X-Memos-Subscription-Stale"), rec.Body.String())
			}
			refreshed, err := subscriptions.Get(item.ID)
			if err != nil || !strings.Contains(refreshed.LastRefreshError, tt.wantError) {
				t.Fatalf("expected refresh error containing %q, got %#v (%v)", tt.wantError, refreshed, err)
			}
		})
	}
}

func TestClashSubscriptionRepairsOnSave(t *testing.T) {
	service, ctx, user := testAPI(t)
	dir := t.TempDir()
	service.Profile = &profile.Profile{Data: dir}
	service.clashSubscriptionStore = newClashVergeSubscriptionStore(filepath.Join(dir, "subscriptions.json"))
	token, err := GenerateAccessToken(user.Username, user.ID, time.Time{}, []byte(service.Secret))
	require.NoError(t, err)
	require.NoError(t, service.UpsertAccessTokenToStore(ctx, user, token, "test"))

	input := upsertClashVergeSubscriptionRequest{Name: "测试", SourceType: clashSubscriptionSourceContent, Content: brokenClashSubscription}
	request := func(method, id string) (echo.Context, *httptest.ResponseRecorder) {
		t.Helper()
		body, err := json.Marshal(input)
		require.NoError(t, err)
		req := httptest.NewRequest(method, "/", strings.NewReader(string(body)))
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+token)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.SetParamNames("id")
		c.SetParamValues(id)
		return c, rec
	}
	c, rec := request(http.MethodPost, "")
	require.NoError(t, service.createClashVergeSubscription(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created clashVergeSubscriptionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)
	cached, err := service.readClashSubscriptionCache(created.ID)
	require.NoError(t, err)
	require.Contains(t, string(cached), "https://doh.pub/dns-query")
	require.NotContains(t, string(cached), "已下线")
	require.Equal(t, 1, strings.Count(string(cached), "name: HK"))

	input.Content = strings.Replace(brokenClashSubscription, "https://doh.pub", "https://dns.google", 1)
	c, rec = request(http.MethodPatch, created.ID)
	require.NoError(t, service.updateClashVergeSubscription(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	cached, err = service.readClashSubscriptionCache(created.ID)
	require.NoError(t, err)
	require.Contains(t, string(cached), "https://dns.google/dns-query")
	require.NotContains(t, string(cached), "已下线")

	input.Content = strings.Replace(brokenClashSubscription, "[HK, 已下线, DIRECT]", "[已下线, DIRECT]", 1)
	c, rec = request(http.MethodPatch, created.ID)
	require.NoError(t, service.updateClashVergeSubscription(c))
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	stillCached, err := service.readClashSubscriptionCache(created.ID)
	require.NoError(t, err)
	require.Equal(t, cached, stillCached)
}

func TestClashSubscriptionCacheConcurrentWrites(t *testing.T) {
	service := &APIV1Service{Profile: &profile.Profile{Data: t.TempDir()}}
	const workers = 16
	start := make(chan struct{})
	done := make(chan error, workers)
	payloads := make(map[string]bool, workers)
	for i := range workers {
		payload := strings.Repeat(string(rune('a'+i)), 256<<10)
		payloads[payload] = true
		go func() {
			<-start
			done <- service.writeClashSubscriptionCache("shared", []byte(payload))
		}()
	}
	close(start)
	for range workers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	actual, err := service.readClashSubscriptionCache("shared")
	if err != nil || !payloads[string(actual)] {
		t.Fatalf("expected one complete payload, got %d bytes (%v)", len(actual), err)
	}
}
