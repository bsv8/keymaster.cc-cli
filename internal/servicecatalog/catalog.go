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

type Services struct {
	Collector           Origin                 `json:"collector"`
	Market              Origin                 `json:"market"`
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
				case "market", "domain", "satSupplier", "arbitrationServices":
				default:
					return nil, fmt.Errorf("KEYMASTER_DEV_SERVICES.%s.%s 未知", name, key)
				}
			}
		}
		if selected, ok := config[network][service]; ok {
			return selected, nil
		}
	}
	if service == "market" || service == "domain" {
		key := "KEYMASTER_MARKET_URL"
		if service == "domain" {
			key = "KEYMASTER_DOMAIN_" + strings.ToUpper(network) + "_URL"
		}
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

func BaseURL(network, service string) (string, error) {
	raw, err := override(network, service)
	if err != nil {
		return "", err
	}
	defaults := Builtin(network)
	origin := defaults.Market
	if service == "domain" {
		origin.BaseURL = defaults.Domain.BaseURL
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
