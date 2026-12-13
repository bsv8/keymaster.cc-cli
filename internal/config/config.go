// Package config manages ~/.km/config.json (settings) and the sibling
// ~/.km/key.json (wallet KeyHold document): first-run initialization,
// network-bound defaults, strict loading and atomic saving.
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bsv8/keymaster.cc-bitfs/arbitration"
	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
	"github.com/bsv8/keymaster.cc-cli/internal/settingsdefaults"
	"github.com/bsv8/keymaster.cc-cli/internal/wallet"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// Version is the config schema version.
const Version = 1

// Default supplier identity (bsv8 gateway); the address differs per network.
const (
	DefaultSupplierID   = "bsv8"
	DefaultSupplierName = "bsv8"
)

// Default supplier gateway addresses from keymaster.cc.
const ()

// Scheduler holds the buyer scheduling kernel settings.
type Scheduler struct {
	MaxBlockPriceSatoshis string `json:"maxBlockPriceSatoshis"`
	PoolBlocks            int    `json:"poolBlocks"`
	TotalSeats            int    `json:"totalSeats"`
	FloatingSeats         int    `json:"floatingSeats"`
	RequestTimeoutMs      int    `json:"requestTimeoutMs"`
}

// Supplier is one SatSubscription gateway entry.
type Supplier struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	PublicKeyHex string   `json:"publicKeyHex"`
	Multiaddrs   []string `json:"multiaddrs"`
	Enabled      bool     `json:"enabled"`
}

// Services holds the external services the CLI depends on.
type Services struct {
	SatSuppliers        []Supplier             `json:"satSuppliers"`
	ArbitrationServices []arbitration.Endpoint `json:"arbitrationServices,omitempty"`
}

// Server holds the seller settings.
type Server struct {
	DefaultSeedPriceSatoshis      string `json:"defaultSeedPriceSatoshis"`
	DefaultFullBlockPriceSatoshis string `json:"defaultFullBlockPriceSatoshis"`
	// ArbiterPublicKeys are the compressed arbiter public keys this server
	// offers in quotes. At least one is required to serve: every pool is
	// 2-of-3 and the buyer must pick an arbiter from the quote.
	ArbiterPublicKeys []string `json:"arbiterPublicKeys,omitempty"`
	// Collector holds the collector submission settings: endpoint and
	// enable flag. Submission state itself is persisted separately in
	// ~/.km/server/collector.json, never inside the rebuildable catalog.
	Collector Collector `json:"collector"`
}

// Collector holds the collector submission settings.
type Collector struct {
	// Enabled turns collection submissions on. Enabling with an empty
	// endpoint is rejected by validation.
	Enabled bool `json:"enabled"`
	// Endpoint is the collector service address, for example
	// https://collector.example.com.
	Endpoint string `json:"endpoint"`
}

// Admin holds the local Web Admin settings.
type Admin struct {
	APIKey string `json:"apiKey"`
}

// Config is the on-disk settings file. The wallet KeyHold document lives in
// the sibling key.json (see KeyPath); settings can be freely overwritten
// without touching the wallet.
type Config struct {
	previous   settingsdefaults.Overrides
	overrides  settingsdefaults.Overrides
	Version    int     `json:"version"`
	BsvNetwork Network `json:"bsvNetwork"`
	WOCAPIKey  string  `json:"wocApiKey"`
	// FeeRateSatoshisPerKb is the miner fee rate used for wallet spends.
	FeeRateSatoshisPerKb int64     `json:"feeRateSatoshisPerKb"`
	Scheduler            Scheduler `json:"scheduler"`
	Services             Services  `json:"services"`
	Server               Server    `json:"server"`
	Admin                Admin     `json:"admin"`
}

// DefaultPath returns ~/.km/config.json.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法定位用户主目录: %w", err)
	}
	return filepath.Join(home, ".km", "config.json"), nil
}

// KeyPath returns the wallet KeyHold file for a config path: key.json
// next to the config file.
func KeyPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "key.json")
}

// LoadKey reads and strictly validates the wallet KeyHold file.
func LoadKey(keyPath string) (*wallet.NetworkKeyHold, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	document, err := wallet.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("钱包文件无效: %w", err)
	}
	return document, nil
}

// VerifyPair checks the settings/key network binding. The two files are
// loaded separately; a network switch in either file is rejected here.
func VerifyPair(cfg *Config, document *wallet.NetworkKeyHold) error {
	if document.BsvNetwork != string(cfg.BsvNetwork) {
		return errors.New("配置网络与钱包网络绑定不一致")
	}
	return nil
}

// writeFileAtomic writes data to path atomically with 0600 permissions.
func writeFileAtomic(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	temporary, err := os.CreateTemp(directory, ".tmp-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入文件失败: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return fmt.Errorf("替换文件失败: %w", err)
	}
	return nil
}

// MigrateEmbeddedWallet splits a pre-split config (with an embedded
// "wallet" document) into key.json plus a wallet-free config. It backs up
// the original file first and never needs the password: the encrypted
// KeyHold blob is moved verbatim. It refuses to run when key.json already
// exists, so an existing wallet is never overwritten. It returns false when
// there is nothing to migrate.
func MigrateEmbeddedWallet(configPath string) (bool, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return false, err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		return false, fmt.Errorf("配置文件不是有效 JSON: %w", err)
	}
	walletRaw, embedded := document["wallet"]
	if !embedded {
		return false, nil
	}
	if _, err := wallet.Parse(walletRaw); err != nil {
		return false, fmt.Errorf("内嵌钱包无效，拒绝迁移: %w", err)
	}
	keyPath := KeyPath(configPath)
	if _, err := os.Stat(keyPath); err == nil {
		return false, fmt.Errorf("钱包文件已存在，拒绝覆盖: %s", keyPath)
	}
	backup := fmt.Sprintf("%s.bak-%d", configPath, time.Now().Unix())
	if err := writeFileAtomic(backup, raw); err != nil {
		return false, fmt.Errorf("备份配置失败: %w", err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, walletRaw, "", "  "); err != nil {
		return false, fmt.Errorf("内嵌钱包无效，拒绝迁移: %w", err)
	}
	indented.WriteByte('\n')
	if err := writeFileAtomic(keyPath, indented.Bytes()); err != nil {
		return false, err
	}
	delete(document, "wallet")
	rewritten, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return false, fmt.Errorf("序列化配置失败: %w", err)
	}
	rewritten = append(rewritten, '\n')
	if err := writeFileAtomic(configPath, rewritten); err != nil {
		return false, err
	}
	return true, nil
}

// Init creates wallet key.json plus settings config with a freshly generated secp256k1 key.
func Init(path string, network Network, password string) (*Config, error) {
	privateKey, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		return nil, fmt.Errorf("生成私钥失败: %w", err)
	}
	serialized := privateKey.Serialize()
	defer clear(serialized)
	return InitWithKey(path, network, password, serialized)
}

// InitWithKey creates the key.json wallet file plus the settings config for
// an explicitly provided 32-byte secp256k1 key (imported or test keys). It
// performs the same defaults and validation as Init.
func InitWithKey(path string, network Network, password string, privateKey []byte) (*Config, error) {
	if !network.Valid() {
		return nil, fmt.Errorf("网络必须是 main 或 test")
	}
	if password == "" {
		return nil, errors.New("钱包密码不能为空")
	}
	if len(privateKey) != 32 {
		return nil, errors.New("私钥必须是 32 字节")
	}
	serialized := append([]byte(nil), privateKey...)
	defer clear(serialized)
	document, err := wallet.Create(serialized, string(network), "km wallet", password, 0)
	if err != nil {
		return nil, err
	}
	apiKey, err := randomToken()
	if err != nil {
		return nil, err
	}

	keyPath := KeyPath(path)
	if _, err := os.Stat(keyPath); err == nil {
		return nil, fmt.Errorf("钱包文件已存在: %s", keyPath)
	}
	keyEncoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化钱包失败: %w", err)
	}
	keyEncoded = append(keyEncoded, '\n')
	if err := writeFileAtomic(keyPath, keyEncoded); err != nil {
		return nil, err
	}
	cfg := initialConfig(network, apiKey)
	if err := cfg.Save(path); err != nil {
		_ = os.Remove(keyPath)
		return nil, err
	}
	return cfg, nil
}

func initialConfig(network Network, apiKey string) *Config {
	price, blockPrice := settingsdefaults.ServerDefaultPrices(string(network))
	maxPrice, poolBlocks, totalSeats, floatingSeats, requestTimeoutMs := settingsdefaults.Scheduler(string(network))
	return &Config{
		Version:              Version,
		BsvNetwork:           network,
		WOCAPIKey:            "",
		FeeRateSatoshisPerKb: settingsdefaults.FeeRateSatoshisPerKb(string(network)),
		Scheduler: Scheduler{
			MaxBlockPriceSatoshis: maxPrice,
			PoolBlocks:            poolBlocks,
			TotalSeats:            totalSeats,
			FloatingSeats:         floatingSeats,
			RequestTimeoutMs:      requestTimeoutMs,
		},
		Services: Services{
			SatSuppliers: []Supplier{{
				ID:           DefaultSupplierID,
				Name:         DefaultSupplierName,
				PublicKeyHex: builtinSupplier(network).PublicKeyHex,
				Multiaddrs:   builtinSupplier(network).Multiaddrs,
				Enabled:      true,
			}},
		},
		Server: Server{
			Collector:                     Collector{Endpoint: servicecatalog.CollectorEndpoint(string(network)), Enabled: settingsdefaults.CollectorEnabled(string(network))},
			DefaultSeedPriceSatoshis:      price,
			DefaultFullBlockPriceSatoshis: blockPrice,
		},
		Admin: Admin{APIKey: apiKey},
	}
}

type settingsFile struct {
	Version    int                        `json:"version"`
	BsvNetwork Network                    `json:"bsvNetwork"`
	WOCAPIKey  string                     `json:"wocApiKey,omitempty"`
	Admin      Admin                      `json:"admin"`
	User       settingsdefaults.Overrides `json:"user,omitempty"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var shell settingsFile
	if err := json.Unmarshal(raw, &shell); err != nil {
		return nil, fmt.Errorf("配置文件不是有效 JSON: %w", err)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("配置文件不是有效 JSON: %w", err)
	}
	if _, embedded := probe["wallet"]; embedded {
		return nil, errors.New("配置仍内嵌钱包字段，请先迁移为 key.json")
	}
	if shell.Version != Version {
		return nil, fmt.Errorf("配置版本不受支持: %d", shell.Version)
	}
	if !shell.BsvNetwork.Valid() {
		return nil, fmt.Errorf("配置网络无效: %q", shell.BsvNetwork)
	}
	cfg := initialConfig(shell.BsvNetwork, shell.Admin.APIKey)
	cfg.WOCAPIKey = shell.WOCAPIKey
	if shell.User != nil {
		for key := range shell.User {
			switch key {
			case "scheduler", "server", "services", "feeRateSatoshisPerKb":
			default:
				return nil, fmt.Errorf("未知用户设置 %s", key)
			}
		}
		data, err := json.Marshal(shell.User)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, err
		}
	}
	cfg.overrides = shell.User
	cfg.previous, err = settingsdefaults.Fields(cfg)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Reset clears user settings to unified defaults (delete semantics).
// Network identity and WOC API key are preserved.
func (c *Config) Reset() {
	fresh := initialConfig(c.BsvNetwork, c.Admin.APIKey)
	fresh.WOCAPIKey = c.WOCAPIKey
	*c = *fresh
}

// Save writes the config atomically with 0600 permissions.
func (c *Config) Save(path string) error {
	if err := c.validate(); err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	before := c.previous
	if before == nil {
		var err error
		before, err = settingsdefaults.Fields(initialConfig(c.BsvNetwork, c.Admin.APIKey))
		if err != nil {
			return err
		}
	}
	after, err := settingsdefaults.Fields(c)
	if err != nil {
		return err
	}
	overrides := c.overrides.Changed(before, after)
	for _, key := range []string{"version", "bsvNetwork", "wocApiKey", "admin"} {
		delete(overrides, key)
	}
	encoded, err := json.MarshalIndent(settingsFile{c.Version, c.BsvNetwork, c.WOCAPIKey, c.Admin, overrides}, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	encoded = append(encoded, '\n')
	temporary, err := os.CreateTemp(directory, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置文件失败: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(encoded); err != nil {
		temporary.Close()
		return fmt.Errorf("写入配置文件失败: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	c.previous = after
	c.overrides = overrides
	return nil
}

var satoshiPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func (c *Config) validate() error {
	if c.Version != Version {
		return fmt.Errorf("配置版本不受支持: %d", c.Version)
	}
	if !c.BsvNetwork.Valid() {
		return fmt.Errorf("配置网络无效: %q", c.BsvNetwork)
	}
	if c.Admin.APIKey == "" {
		return errors.New("配置缺少管理 API Key")
	}
	if c.FeeRateSatoshisPerKb < 1 || c.FeeRateSatoshisPerKb > 1_000_000 {
		return errors.New("手续费率无效")
	}
	if !satoshiPattern.MatchString(c.Scheduler.MaxBlockPriceSatoshis) {
		return errors.New("调度器缺省块价无效")
	}
	if c.Scheduler.PoolBlocks < 1 || c.Scheduler.TotalSeats < 2 || c.Scheduler.FloatingSeats < 1 ||
		c.Scheduler.FloatingSeats >= c.Scheduler.TotalSeats || c.Scheduler.RequestTimeoutMs < 1 {
		return errors.New("调度器设置无效")
	}
	for _, price := range []string{c.Server.DefaultSeedPriceSatoshis, c.Server.DefaultFullBlockPriceSatoshis} {
		if !satoshiPattern.MatchString(price) {
			return errors.New("server 缺省售价无效")
		}
	}
	if c.Server.Collector.Enabled && c.Server.Collector.Endpoint == "" {
		return errors.New("启用采集上报需要 server.collector.endpoint")
	}
	for _, supplier := range c.Services.SatSuppliers {
		if supplier.ID == "" || !regexp.MustCompile(`^(02|03)[0-9a-f]{64}$`).MatchString(supplier.PublicKeyHex) || len(supplier.Multiaddrs) == 0 {
			return fmt.Errorf("供应商配置无效: %s", supplier.ID)
		}
	}
	for _, endpoint := range c.Services.ArbitrationServices {
		if _, err := endpoint.AddressInfo(); err != nil {
			return err
		}
	}
	if strings.Contains(c.WOCAPIKey, "\n") {
		return errors.New("WOC API Key 无效")
	}
	return nil
}

// ClientUnresolvedDir returns the client-level unresolved history directory
// (~/.km/client/unresolved by default). It is deliberately independent of any
// seed-hash working directory.
func ClientUnresolvedDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "client", "unresolved")
}

func builtinSupplier(network Network) servicecatalog.Supplier {
	return servicecatalog.Builtin(string(network)).SatSupplier
}

func randomToken() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("生成随机值失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}
