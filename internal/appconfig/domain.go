package appconfig

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/bsv8/keymaster.cc-cli/connectorigin"
	secp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

const BuiltinDomainID = "bsv8"

type DomainServer struct {
	BaseURL  string   `json:"baseUrl"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Network  string   `json:"network"`
	Suffixes []string `json:"suffixes"`
	// PublisherPublicKeyHex 为钱包配置内的可信发布者公钥（可选），仅用于域名注册报价验签。
	PublisherPublicKeyHex string `json:"publisherPublicKeyHex,omitempty"`
}

var suffixPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func NormalizeDomainSuffix(value string) string {
	suffix := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "."))
	if !suffixPattern.MatchString(suffix) {
		return ""
	}
	return suffix
}

func NormalizeDomainSuffixes(values []string) ([]string, error) {
	suffixes := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, raw := range values {
		suffix := NormalizeDomainSuffix(raw)
		if suffix == "" || seen[suffix] {
			return nil, fmt.Errorf("无效或重复的域名后缀: %q", raw)
		}
		seen[suffix] = true
		suffixes = append(suffixes, suffix)
	}
	if len(suffixes) == 0 {
		return nil, fmt.Errorf("域名服务须声明至少一个后缀")
	}
	sort.Strings(suffixes)
	return suffixes, nil
}

var domainServiceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func ValidDomainServiceID(id string) bool {
	return domainServiceIDPattern.MatchString(id)
}

var compressedPublicKeyPattern = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)

// ValidCompressedPublicKeyHex 校验压缩公钥 hex 格式与曲线点有效性。
func ValidCompressedPublicKeyHex(value string) bool {
	if !compressedPublicKeyPattern.MatchString(value) {
		return false
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return false
	}
	_, err = secp256k1.ParsePubKey(raw)
	return err == nil
}

// DomainServiceOrigin normalizes an HTTPS origin or a loopback HTTP origin.
func DomainServiceOrigin(raw string) (string, error) {
	origin, err := connectorigin.CanonicalOrigin(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	u, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if u.Scheme != "https" && host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return "", fmt.Errorf("域名服务须使用 HTTPS 或本机 HTTP")
	}
	return origin, nil
}

func validateDomainServers(servers []DomainServer) error {
	ids := map[string]bool{BuiltinDomainID: true}
	owners := map[string]string{BuiltinDomainID: "BSV8"}
	for i := range servers {
		server := &servers[i]
		if server.Network != "main" && server.Network != "test" {
			return fmt.Errorf("域名服务网络须为 main 或 test")
		}
		server.Name = strings.TrimSpace(server.Name)
		if !ValidDomainServiceID(server.ID) || server.Name == "" {
			return fmt.Errorf("域名服务须填写合法 ID 和显示名称")
		}
		if ids[strings.ToLower(server.ID)] {
			return fmt.Errorf("域名服务 ID 已占用: %s", server.ID)
		}
		ids[strings.ToLower(server.ID)] = true
		origin, err := DomainServiceOrigin(server.BaseURL)
		if err != nil {
			return fmt.Errorf("域名服务 %s 的地址无效: %w", server.ID, err)
		}
		server.BaseURL = origin
		if server.PublisherPublicKeyHex != "" && !ValidCompressedPublicKeyHex(server.PublisherPublicKeyHex) {
			return fmt.Errorf("域名服务发布者公钥无效: %s", server.ID)
		}
		server.Suffixes, err = NormalizeDomainSuffixes(server.Suffixes)
		if err != nil {
			return fmt.Errorf("域名服务 %s: %w", server.ID, err)
		}
		for _, suffix := range server.Suffixes {
			if owner := owners[suffix]; owner != "" {
				return fmt.Errorf("域名后缀 .%s 已由 %s 管理", suffix, owner)
			}
			owners[suffix] = server.Name
		}
	}
	return nil
}
