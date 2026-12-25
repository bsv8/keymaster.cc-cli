package servicecatalog

import (
	"os"
	"strings"
	"testing"
)

func TestBuiltinAppsDefaults(t *testing.T) {
	apps, err := BuiltinApps("test")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 3 {
		t.Fatalf("want 3 built-in apps, got %v", apps)
	}
	byID := map[string]BuiltinApp{}
	for _, app := range apps {
		byID[app.ID] = app
		if app.Name == "" || app.URL == "" {
			t.Fatalf("incomplete entry: %+v", app)
		}
	}
	if byID["market"].URL != "https://market-test.bsv8.com" {
		t.Fatalf("market test url = %q", byID["market"].URL)
	}
	if byID["name"].URL != "https://name-test.bsv8.com" {
		t.Fatalf("name test url = %q", byID["name"].URL)
	}
	if byID["aunel"].URL != "https://aunel-test.bsv8.com" {
		t.Fatalf("aunel test url = %q", byID["aunel"].URL)
	}
	main, err := BuiltinApps("main")
	if err != nil {
		t.Fatal(err)
	}
	if main[0].URL != "https://market.bsv8.com" {
		t.Fatalf("market main url = %q", main[0].URL)
	}
}

func TestBuiltinAppsDevOverrideByID(t *testing.T) {
	t.Setenv("KEYMASTER_ENV", "dev")
	t.Setenv("KEYMASTER_DEV_SERVICES", `{"test":{"builtinApps":[{"id":"market","name":"Market","url":"https://firebat.int.popwu.com:8099"}]}}`)
	apps, err := BuiltinApps("test")
	if err != nil {
		t.Fatal(err)
	}
	if apps[0].ID != "market" || apps[0].URL != "https://firebat.int.popwu.com:8099" {
		t.Fatalf("override not applied: %+v", apps[0])
	}
	// Uncovered entries keep catalog defaults.
	if apps[1].URL != "https://name-test.bsv8.com" || apps[2].URL != "https://aunel-test.bsv8.com" {
		t.Fatalf("uncovered entries changed: %+v", apps)
	}
	// Main network is untouched.
	main, err := BuiltinApps("main")
	if err != nil {
		t.Fatal(err)
	}
	if main[0].URL != "https://market.bsv8.com" {
		t.Fatalf("main changed by test override: %+v", main[0])
	}
}

func TestBuiltinAppsDevOverrideErrors(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"unknown id", `{"test":{"builtinApps":[{"id":"bogus","name":"X","url":"https://example.com"}]}}`, "未知内置标识"},
		{"duplicate id", `{"test":{"builtinApps":[{"id":"market","name":"M","url":"https://a.example.com"},{"id":"market","name":"M","url":"https://b.example.com"}]}}`, "重复"},
		{"http remote", `{"test":{"builtinApps":[{"id":"market","name":"M","url":"http://example.com"}]}}`, "HTTPS"},
		{"query", `{"test":{"builtinApps":[{"id":"market","name":"M","url":"https://example.com/?x=1"}]}}`, "有效入口地址"},
		{"unknown field", `{"test":{"builtinApps":[{"id":"market","name":"M","url":"https://example.com","extra":1}]}}`, "必须是数组"},
		{"market key rejected", `{"test":{"market":{"baseUrl":"https://example.com"}}}`, "未知"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEYMASTER_ENV", "dev")
			t.Setenv("KEYMASTER_DEV_SERVICES", tc.raw)
			_, err := BuiltinApps("test")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestBaseURLServices(t *testing.T) {
	t.Setenv("KEYMASTER_ENV", "")
	if err := os.Unsetenv("KEYMASTER_DEV_SERVICES"); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("KEYMASTER_DOMAIN_TEST_URL"); err != nil {
		t.Fatal(err)
	}
	domain, err := BaseURL("test", "domain")
	if err != nil {
		t.Fatal(err)
	}
	if domain != "https://name-test.bsv8.com" {
		t.Fatalf("domain = %q", domain)
	}
	collector, err := BaseURL("test", "collector")
	if err != nil {
		t.Fatal(err)
	}
	if collector != "https://collector-test.bsv8.com" {
		t.Fatalf("collector = %q", collector)
	}
	if _, err := BaseURL("test", "market"); err == nil {
		t.Fatal("market service must be rejected")
	}
	if _, err := BaseURL("test", "bogus"); err == nil {
		t.Fatal("unknown service must be rejected")
	}
	if got := CollectorEndpoint("test"); got != "https://collector-test.bsv8.com" {
		t.Fatalf("CollectorEndpoint = %q", got)
	}
}
