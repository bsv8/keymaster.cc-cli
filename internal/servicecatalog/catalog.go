// Package servicecatalog resolves built-in Keymaster endpoints for a wallet network.
package servicecatalog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/bsv8/keymaster.cc-bitfs/arbitration"
	"github.com/bsv8/keymaster.cc-cli/connectorigin"
)

//go:embed keymaster-services.json
var source []byte

type Origin struct {
	BaseURL string `json:"baseUrl"`
}

type DomainOrigin struct {
	BaseURL               string `json:"baseUrl"`
	PublisherPublicKeyHex string `json:"publisherPublicKeyHex"`
}

type Supplier struct {
	Name         string   `json:"name"`
	PublicKeyHex string   `json:"publicKeyHex"`
	Multiaddrs   []string `json:"multiaddrs"`
}

type BuiltinApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

type Services struct {
	Collector           Origin                 `json:"collector"`
	BuiltinApps         []BuiltinApp           `json:"builtinApps"`
	Domain              DomainOrigin           `json:"domain"`
	SatSupplier         Supplier               `json:"satSupplier"`
	ArbitrationServices []arbitration.Endpoint `json:"arbitrationServices"`
}

func Builtin(network string) Services {
	var catalog map[string]Services
	if err := json.Unmarshal(source, &catalog); err != nil {
		panic(err)
	}
	return catalog[network]
}

// CollectorEndpoint is the official origin. CLI user targets are configured separately.
func CollectorEndpoint(network string) string {
	return strings.TrimRight(Builtin(network).Collector.BaseURL, "/")
}

func override(network, service string) (json.RawMessage, error) {
	if network != "main" && network != "test" {
		return nil, fmt.Errorf("服务目录需要明确的钱包网络")
	}
	dev := os.Getenv("KEYMASTER_ENV") == "dev"
	if raw, ok := os.LookupEnv("KEYMASTER_DEV_SERVICES"); dev && ok {
		var config map[string]map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &config); err != nil || config == nil {
			return nil, fmt.Errorf("KEYMASTER_DEV_SERVICES 必须是 JSON 对象")
		}
		for name, row := range config {
			if (name != "main" && name != "test") || row == nil {
				return nil, fmt.Errorf("KEYMASTER_DEV_SERVICES.%s 必须是 main 或 test 对象", name)
			}
			for key := range row {
				switch key {
				case "domain", "satSupplier", "arbitrationServices", "builtinApps":
				default:
					return nil, fmt.Errorf("KEYMASTER_DEV_SERVICES.%s.%s 未知", name, key)
				}
			}
		}
		if selected, ok := config[network][service]; ok {
			return selected, nil
		}
	}
	if service == "domain" {
		key := "KEYMASTER_DOMAIN_" + strings.ToUpper(network) + "_URL"
		if base := strings.TrimSpace(os.Getenv(key)); base != "" {
			return json.Marshal(Origin{BaseURL: base})
		}
	}
	if dev {
		keys := map[string]string{"satSupplier": "KEYMASTER_DEV_SAT_SUPPLIER", "arbitrationServices": "KEYMASTER_DEV_ARBITRATION_SERVICES"}
		if raw, ok := os.LookupEnv(keys[service]); ok {
			return json.RawMessage(raw), nil
		}
	}
	return nil, nil
}

// BuiltinApps returns the effective built-in app entries for a network:
// catalog defaults, with dev overrides replacing entries by fixed id.
// Order matches the catalog.
func BuiltinApps(network string) ([]BuiltinApp, error) {
	if network != "main" && network != "test" {
		return nil, fmt.Errorf("服务目录需要明确的钱包网络")
	}
	base := Builtin(network).BuiltinApps
	known := map[string]int{}
	for i, entry := range base {
		if err := validateBuiltinApp(network, entry); err != nil {
			return nil, err
		}
		known[entry.ID] = i
	}
	raw, err := override(network, "builtinApps")
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return append([]BuiltinApp(nil), base...), nil
	}
	var replacements []BuiltinApp
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&replacements); err != nil || replacements == nil {
		return nil, fmt.Errorf("%s.builtinApps 必须是数组", network)
	}
	seen := map[string]bool{}
	for _, entry := range replacements {
		if err := validateBuiltinApp(network, entry); err != nil {
			return nil, err
		}
		index, ok := known[entry.ID]
		if !ok {
			return nil, fmt.Errorf("%s.builtinApps.%s 未知内置标识", network, entry.ID)
		}
		if seen[entry.ID] {
			return nil, fmt.Errorf("%s.builtinApps.%s 重复", network, entry.ID)
		}
		seen[entry.ID] = true
		base[index] = entry
	}
	return base, nil
}

func validateBuiltinApp(network string, entry BuiltinApp) error {
	if strings.TrimSpace(entry.ID) == "" {
		return fmt.Errorf("%s.builtinApps.id 必须是非空字符串", network)
	}
	if strings.TrimSpace(entry.Name) == "" {
		return fmt.Errorf("%s.builtinApps[%s].name 必须是非空字符串", network, entry.ID)
	}
	raw := strings.TrimSpace(entry.URL)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%s.builtinApps[%s].url 必须是有效入口地址", network, entry.ID)
	}
	host := parsed.Hostname()
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && loopback) {
		return fmt.Errorf("%s.builtinApps[%s].url 须为 HTTPS 入口或本机 HTTP", network, entry.ID)
	}
	return nil
}

func BaseURL(network, service string) (string, error) {
	var origin Origin
	switch service {
	case "domain":
		origin.BaseURL = Builtin(network).Domain.BaseURL
	case "collector":
		origin.BaseURL = Builtin(network).Collector.BaseURL
	default:
		return "", fmt.Errorf("未知服务 %q", service)
	}
	raw, err := override(network, service)
	if err != nil {
		return "", err
	}
	if raw != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || json.Unmarshal(fields["baseUrl"], &origin.BaseURL) != nil || string(fields["baseUrl"]) == "null" {
			return "", fmt.Errorf("%s.%s 必须提供 baseUrl", network, service)
		}
	}
	value := strings.TrimSpace(origin.BaseURL)
	canonical, err := connectorigin.CanonicalOrigin(value)
	if err != nil || strings.ContainsAny(value, "?#") {
		return "", fmt.Errorf("%s.%s.baseUrl 必须是有效基址", network, service)
	}
	base, err := url.Parse(canonical)
	if err != nil {
		return "", fmt.Errorf("%s.%s.baseUrl 必须是有效基址", network, service)
	}
	host := base.Hostname()
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if base.Scheme != "https" && !loopback {
		return "", fmt.Errorf("%s.%s.baseUrl 须为 HTTPS 基址或本机 HTTP", network, service)
	}
	return canonical, nil
}

func SatSupplier(network string) (Supplier, error) {
	raw, err := override(network, "satSupplier")
	if err != nil {
		return Supplier{}, err
	}
	supplier := Builtin(network).SatSupplier
	if raw != nil {
		supplier = Supplier{Name: "dev 网关"}
		if err := json.Unmarshal(raw, &supplier); err != nil {
			return Supplier{}, fmt.Errorf("%s.satSupplier: %w", network, err)
		}
	}
	if strings.TrimSpace(supplier.Name) == "" || len(supplier.Multiaddrs) == 0 {
		return Supplier{}, fmt.Errorf("%s.satSupplier 需要有效名称和非空 multiaddrs", network)
	}
	for _, addr := range supplier.Multiaddrs {
		if _, err := (arbitration.Endpoint{PublicKeyHex: supplier.PublicKeyHex, Address: addr}).AddressInfo(); err != nil {
			return Supplier{}, fmt.Errorf("%s.satSupplier.multiaddrs: %w", network, err)
		}
	}
	return supplier, nil
}

// Arbitration returns whether the selected directory replaces even configured entries.
func Arbitration(network string) ([]arbitration.Endpoint, bool, error) {
	raw, err := override(network, "arbitrationServices")
	if err != nil {
		return nil, false, err
	}
	endpoints := Builtin(network).ArbitrationServices
	if raw != nil {
		if err := json.Unmarshal(raw, &endpoints); err != nil || endpoints == nil {
			return nil, false, fmt.Errorf("%s.arbitrationServices 必须是 JSON 数组", network)
		}
	}
	keys := map[string]bool{}
	for i := range endpoints {
		endpoint := &endpoints[i]
		if endpoint.Name == "" {
			endpoint.Name = "dev 仲裁"
		}
		if strings.TrimSpace(endpoint.Name) == "" {
			return nil, false, fmt.Errorf("%s.arbitrationServices[%d].name 无效", network, i)
		}
		if _, err := endpoint.AddressInfo(); err != nil {
			return nil, false, fmt.Errorf("%s.arbitrationServices[%d]: %w", network, i, err)
		}
		if keys[endpoint.PublicKeyHex] {
			return nil, false, fmt.Errorf("%s.arbitrationServices[%d] 公钥重复", network, i)
		}
		keys[endpoint.PublicKeyHex] = true
	}
	return endpoints, raw != nil, nil
}
