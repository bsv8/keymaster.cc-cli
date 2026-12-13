// Package settingsdefaults resolves unified settings defaults for a wallet network.
//
// Source: BSV8_Engineering/ops/keymaster-settings/keymaster-settings.json.
// Top level is split main/test; even identical values are stored separately
// so future network divergence needs no source reshape.
package settingsdefaults

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed keymaster-settings.json
var source []byte

type vault struct {
	AutoLockTimeoutMs int64 `json:"autoLockTimeoutMs"`
}

type background struct {
	DefaultIntervalMs int64            `json:"defaultIntervalMs"`
	TaskDefaults      map[string]int64 `json:"taskDefaults"`
}

type chainFee struct {
	DefaultPolicy string `json:"defaultPolicy"`
}

type woc struct {
	RequestsPerSecond int `json:"requestsPerSecond"`
}

type priceLimits struct {
	SeedMaxPriceSatoshis  string `json:"seedMaxPriceSatoshis"`
	BlockMaxPriceSatoshis string `json:"blockMaxPriceSatoshis"`
}

type readConcurrency struct {
	MediaBlockReadConcurrency  int `json:"mediaBlockReadConcurrency"`
	GlobalSeedReadConcurrency  int `json:"globalSeedReadConcurrency"`
	GlobalBlockReadConcurrency int `json:"globalBlockReadConcurrency"`
	GlobalStatConcurrency      int `json:"globalStatConcurrency"`
}

type buyer struct {
	BuyerAutoPurchaseEnabled  bool   `json:"buyerAutoPurchaseEnabled"`
	MaxFullBlockPriceSatoshis string `json:"maxFullBlockPriceSatoshis"`
	MaxConcurrentDownloads    int    `json:"maxConcurrentDownloads"`
	RefundDelayBlocks         int    `json:"refundDelayBlocks"`
	PoolBlocks                int    `json:"poolBlocks"`
	StreamSeedPoolBlocks      int    `json:"streamSeedPoolBlocks"`
	SchedulerTotalSeats       int    `json:"schedulerTotalSeats"`
	SchedulerSeatsPerSeller   int    `json:"schedulerSeatsPerSeller"`
	SchedulerFloatingSeats    int    `json:"schedulerFloatingSeats"`
	SchedulerRequestTimeoutMs int    `json:"schedulerRequestTimeoutMs"`
	SchedulerMode             string `json:"schedulerMode"`
}

type scheduler struct {
	MaxFullBlockPriceSatoshis string `json:"maxFullBlockPriceSatoshis"`
	PoolBlocks                int    `json:"poolBlocks"`
	TotalSeats                int    `json:"totalSeats"`
	FloatingSeats             int    `json:"floatingSeats"`
	RequestTimeoutMs          int    `json:"requestTimeoutMs"`
}

type seller struct {
	SeedPriceSatoshis           string   `json:"seedPriceSatoshis"`
	FullBlockPriceSatoshis      string   `json:"fullBlockPriceSatoshis"`
	MaxBlocksPerBatch           int      `json:"maxBlocksPerBatch"`
	StreamSeedMaxBlocksPerBatch int      `json:"streamSeedMaxBlocksPerBatch"`
	QuoteLifetimeSeconds        int      `json:"quoteLifetimeSeconds"`
	PaymentTimeoutSeconds       int      `json:"paymentTimeoutSeconds"`
	SupportedArbiterPublicKeys  []string `json:"supportedArbiterPublicKeys"`
	MaxConcurrentSales          int      `json:"maxConcurrentSales"`
	MinRefundDelayBlocks        int      `json:"minRefundDelayBlocks"`
}

type msfile struct {
	PriceLimits     priceLimits     `json:"priceLimits"`
	ReadConcurrency readConcurrency `json:"readConcurrency"`
	Buyer           buyer           `json:"buyer"`
	Scheduler       scheduler       `json:"scheduler"`
	Seller          seller          `json:"seller"`
}

type networkDefaults struct {
	Vault struct {
		AutoLockTimeoutMs int64 `json:"autoLockTimeoutMs"`
	} `json:"vault"`
	Background background `json:"background"`
	ChainFee   chainFee   `json:"chainFee"`
	Woc        woc        `json:"woc"`
	Msfile     msfile     `json:"msfile"`
	Cli        struct {
		FeeRateSatoshisPerKb int64 `json:"feeRateSatoshisPerKb"`
		ServerDefaultPrices  struct {
			SeedPriceSatoshis      string `json:"seedPriceSatoshis"`
			FullBlockPriceSatoshis string `json:"fullBlockPriceSatoshis"`
		} `json:"serverDefaultPrices"`
		Collector struct {
			Enabled bool `json:"enabled"`
		} `json:"collector"`
	} `json:"cli"`
}

func byNetwork(network string) networkDefaults {
	var catalog map[string]networkDefaults
	if err := json.Unmarshal(source, &catalog); err != nil {
		panic(err)
	}
	selected, ok := catalog[network]
	if !ok {
		panic(fmt.Sprintf("settings defaults need explicit main/test network, got %q", network))
	}
	return selected
}

// FeeRateSatoshisPerKb returns CLI miner fee default for network.
func FeeRateSatoshisPerKb(network string) int64 {
	return byNetwork(network).Cli.FeeRateSatoshisPerKb
}

// Scheduler returns CLI buyer scheduling kernel defaults for network.
func Scheduler(network string) (maxBlockPrice string, poolBlocks, totalSeats, floatingSeats, requestTimeoutMs int) {
	s := byNetwork(network).Msfile.Scheduler
	return s.MaxFullBlockPriceSatoshis, s.PoolBlocks, s.TotalSeats, s.FloatingSeats, s.RequestTimeoutMs
}

// ServerDefaultPrices returns CLI server default prices for network.
func ServerDefaultPrices(network string) (seed, fullBlock string) {
	p := byNetwork(network).Cli.ServerDefaultPrices
	return p.SeedPriceSatoshis, p.FullBlockPriceSatoshis
}

// CollectorEnabled controls the initial state of the official CLI collector.
func CollectorEnabled(network string) bool {
	return byNetwork(network).Cli.Collector.Enabled
}

// WocRequestsPerSecond returns WOC rate default (currently identical across networks).
func WocRequestsPerSecond(network string) int {
	return byNetwork(network).Woc.RequestsPerSecond
}
