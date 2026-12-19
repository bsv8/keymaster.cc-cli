package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/appconfig"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

const domainMaxProfiles = 100

var domainHTTP = &http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type domainImage struct {
	SeedHashHex string `json:"seedHashHex"`
}

type domainProfile struct {
	PublicKeyHex string            `json:"publicKeyHex"`
	Domain       string            `json:"domain"`
	Avatar       *domainImage      `json:"avatar,omitempty"`
	Header       *domainImage      `json:"header,omitempty"`
	Text         map[string]string `json:"text,omitempty"`
	ExpiresAt    int64             `json:"expiresAt"`
}

type domainProfileResult struct {
	PublicKeyHex *string        `json:"publicKeyHex"`
	Profile      *domainProfile `json:"profile,omitempty"`
	Error        *struct {
		Code string `json:"code"`
	} `json:"error,omitempty"`
}

type domainProfiles struct {
	Results []domainProfileResult `json:"results"`
}

func domainValidName(name string) bool {
	return name != "" && len(name) <= 255 && !strings.ContainsAny(name, "./")
}

func domainValidKey(key string) bool {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 33 || key != strings.ToLower(key) {
		return false
	}
	_, err = secp256k1.ParsePubKey(raw)
	return err == nil
}

func validDomainProfileItem(item domainProfileResult, input string, suffixes []string) bool {
	if item.PublicKeyHex == nil || *item.PublicKeyHex != input {
		return false
	}
	if item.Error != nil {
		switch item.Error.Code {
		case "invalid_public_key", "name_not_found", "primary_name_required":
			return item.Profile == nil
		}
		return false
	}
	p := item.Profile
	if p == nil {
		return false
	}
	name, suffix, qualified := strings.Cut(p.Domain, ".")
	return qualified && slices.Contains(suffixes, suffix) && p.PublicKeyHex == input && domainValidKey(p.PublicKeyHex) &&
		domainValidName(name) && p.ExpiresAt > 0 && p.ExpiresAt <= (1<<53)-1 &&
		(p.Avatar == nil || seedHashPattern.MatchString(p.Avatar.SeedHashHex)) &&
		(p.Header == nil || seedHashPattern.MatchString(p.Header.SeedHashHex))
}

func configuredDomainServer(servers []appconfig.DomainServer, network, id, suffix string) (appconfig.DomainServer, error) {
	if (id == "" || id == appconfig.BuiltinDomainID) && (suffix == "" || suffix == appconfig.BuiltinDomainID) {
		origin, err := servicecatalog.BaseURL(network, "domain")
		return appconfig.DomainServer{ID: appconfig.BuiltinDomainID, BaseURL: origin, Suffixes: []string{appconfig.BuiltinDomainID}}, err
	}
	for _, server := range servers {
		if server.Network == network && (id == "" || server.ID == id) &&
			(suffix == "" || slices.Contains(server.Suffixes, suffix)) {
			return server, nil
		}
	}
	return appconfig.DomainServer{}, nil
}

func readDomainSuffixes(ctx context.Context, origin, network string) ([]string, *kmapi.ErrorDetail) {
	var config struct {
		Network  string   `json:"network"`
		Service  string   `json:"service"`
		Suffixes []string `json:"suffixes"`
	}
	if perr := domainCall(ctx, http.MethodGet, origin+"/v1/config", nil, 16<<10, &config); perr != nil {
		return nil, perr
	}
	if config.Network != network && (config.Network == "main" || config.Network == "test") {
		return nil, errDetail("domain_network_mismatch", "域名服务网络与钱包网络不一致")
	}
	service, err := appconfig.DomainServiceOrigin(config.Service)
	suffixes, suffixErr := appconfig.NormalizeDomainSuffixes(config.Suffixes)
	if err != nil || service != origin || config.Network != network || suffixErr != nil {
		return nil, domainUnavailable()
	}
	return suffixes, nil
}

func discoverDomainServers(ctx context.Context, requested []kmapi.DomainServer, current []appconfig.DomainServer) ([]appconfig.DomainServer, *kmapi.ErrorDetail) {
	servers := make([]appconfig.DomainServer, 0, len(requested))
	for _, input := range requested {
		origin, err := appconfig.DomainServiceOrigin(input.BaseURL)
		publisherHex := ""
		if input.PublisherPublicKeyHex != nil {
			publisherHex = strings.TrimSpace(*input.PublisherPublicKeyHex)
		}
		if err != nil || !appconfig.ValidDomainServiceID(input.ID) || strings.EqualFold(input.ID, appconfig.BuiltinDomainID) ||
			strings.TrimSpace(input.Name) == "" || (input.Network != "test" && input.Network != "main") ||
			(publisherHex != "" && !appconfig.ValidCompressedPublicKeyHex(publisherHex)) {
			return nil, errDetail(kmapi.ErrBadRequest, "第三方域名服务配置无效")
		}
		var suffixes []string
		for _, saved := range current {
			if input.Suffixes != nil && input.ID == saved.ID && input.Network == saved.Network && origin == saved.BaseURL {
				suffixes = saved.Suffixes
				break
			}
		}
		if suffixes == nil {
			var perr *kmapi.ErrorDetail
			suffixes, perr = readDomainSuffixes(ctx, origin, input.Network)
			if perr != nil {
				return nil, perr
			}
		}
		servers = append(servers, appconfig.DomainServer{ID: input.ID, Name: input.Name, Network: input.Network, BaseURL: origin, Suffixes: suffixes, PublisherPublicKeyHex: publisherHex})
	}
	return servers, nil
}

func domainUnavailable() *kmapi.ErrorDetail {
	return errDetail("domain_service_unavailable", "域名服务不可用或返回了无效的数据")
}

func domainCall(ctx context.Context, method, endpoint string, body []byte, limit int64, result any) *kmapi.ErrorDetail {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return domainUnavailable()
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := domainHTTP.Do(req)
	if err != nil {
		if os.Getenv("KEYMASTER_ENV") == "dev" && ctx.Err() == nil {
			log.Printf("domain query: HTTP request failed: %v", err)
		}
		return domainUnavailable()
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var fault struct {
			Error struct{ Code string } `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&fault) == nil {
			switch {
			case res.StatusCode == http.StatusBadRequest && fault.Error.Code == "invalid_name":
				return errDetail("invalid_name", "域名无效")
			case res.StatusCode == http.StatusNotFound && fault.Error.Code == "name_not_found":
				return errDetail("name_not_found", "域名不存在或已到期")
			}
		}
		return domainUnavailable()
	}
	reader := &io.LimitedReader{R: res.Body, N: limit + 1}
	decoder := json.NewDecoder(reader)
	if decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF || reader.N == 0 {
		return domainUnavailable()
	}
	return nil
}

func (d *Daemon) opConnectDomain(ctx context.Context, network, method string, params map[string]any) (any, map[string][]byte, *kmapi.ErrorDetail) {
	id := ""
	if raw, present := params["serviceId"]; present {
		var ok bool
		id, ok = raw.(string)
		if !ok || !appconfig.ValidDomainServiceID(id) {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "域名服务 ID 无效")
		}
	}
	arg := "domain"
	if method == "domain.profiles" {
		arg = "publicKeys"
	}
	for key := range params {
		if key != arg && key != "serviceId" {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "未知域名查询参数")
		}
	}
	var keys []string
	var name, suffix string
	if method == "domain.profiles" {
		values, ok := params[arg].([]any)
		if !ok || len(values) > domainMaxProfiles {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "至多允许查询 100 个公钥")
		}
		keys = make([]string, len(values))
		for i, value := range values {
			key, ok := value.(string)
			if !ok {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "公钥须为字符串")
			}
			keys[i] = key
		}
	} else {
		value, ok := params[arg].(string)
		if !ok {
			return nil, nil, errDetail("invalid_name", "域名无效")
		}
		label, extension, qualified := strings.Cut(value, ".")
		if !domainValidName(label) || (qualified && (appconfig.NormalizeDomainSuffix(extension) == "" || strings.ContainsAny(extension, ". \t\r\n"))) {
			return nil, nil, errDetail("invalid_name", "域名无效")
		}
		name, suffix = label, appconfig.BuiltinDomainID
		if qualified {
			suffix = appconfig.NormalizeDomainSuffix(extension)
		}
	}
	_, settings, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, "无法读取域名服务配置")
	}
	server, err := configuredDomainServer(settings.DomainServers, network, id, suffix)
	if err != nil {
		return nil, nil, errDetail("domain_service_not_configured", err.Error())
	}
	if server.BaseURL == "" {
		return nil, nil, errDetail("domain_service_not_configured", "当前网络未配置指定的域名服务")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	suffixes, perr := readDomainSuffixes(ctx, server.BaseURL, network)
	if perr != nil {
		return nil, nil, perr
	}
	if !slices.Equal(suffixes, server.Suffixes) {
		return nil, nil, domainUnavailable()
	}
	if method == "domain.profiles" {
		return connectDomainProfiles(ctx, server, keys)
	}
	var record struct {
		Owner struct {
			PublicKeyHex string `json:"publicKeyHex"`
		} `json:"owner"`
	}
	if perr := domainCall(ctx, http.MethodGet, server.BaseURL+"/v1/names/"+url.PathEscape(name)+"?suffix="+url.QueryEscape(suffix), nil, 1<<20, &record); perr != nil {
		return nil, nil, perr
	}
	key := record.Owner.PublicKeyHex
	if !domainValidKey(key) {
		return nil, nil, domainUnavailable()
	}
	return map[string]string{"publicKeyHex": key}, nil, nil
}

func connectDomainProfiles(ctx context.Context, server appconfig.DomainServer, keys []string) (any, map[string][]byte, *kmapi.ErrorDetail) {
	body, err := json.Marshal(map[string][]string{"publicKeys": keys})
	if err != nil || len(body) > 192<<10 {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "域名查询请求过大")
	}
	var result domainProfiles
	// Public records can fill more than the APIProtocol JSON control message permits.
	// 100 × 64 text entries of 2048 bytes may grow sixfold with JSON escapes.
	if perr := domainCall(ctx, http.MethodPost, server.BaseURL+"/v1/owners/profiles", body, 80<<20, &result); perr != nil {
		return nil, nil, perr
	}
	if result.Results == nil || len(result.Results) != len(keys) {
		return nil, nil, domainUnavailable()
	}
	for i, item := range result.Results {
		if !validDomainProfileItem(item, keys[i], server.Suffixes) {
			return nil, nil, domainUnavailable()
		}
	}
	var encoded bytes.Buffer
	compressed := gzip.NewWriter(&encoded)
	err = json.NewEncoder(compressed).Encode(result)
	closeErr := compressed.Close()
	if err != nil || closeErr != nil || int64(encoded.Len()) > kmapi.DefaultLimits().BinarySingleMaxBytes {
		return nil, nil, domainUnavailable()
	}
	return struct{}{}, map[string][]byte{"profiles": encoded.Bytes()}, nil
}
