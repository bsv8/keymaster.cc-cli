package daemon

import (
	"encoding/json"
	"os"
	"testing"
)

// 跨端共享向量（工程仓 parity/payment-validation/vectors.json）驱动：
// 环境变量 PAYMENT_VALIDATION_VECTORS 未设置时跳过（由 parity 运行器注入）。
// 本文件仅为 harness；向量正文在工程仓长期维护。

type paymentVectorFile struct {
	WalletPublicKeyHex string `json:"walletPublicKeyHex"`
	Cases              []struct {
		Name   string         `json:"name"`
		Params map[string]any `json:"params"`
		SDK    string         `json:"sdk"`
		Build  struct {
			Expect                   string `json:"expect"`
			Network                  string `json:"network"`
			CurrentHeight            *int64 `json:"currentHeight"`
			TrustedPublisherPublicKeyHex *string `json:"trustedPublisherPublicKeyHex"`
			Verified                 *bool  `json:"verified"`
			Identified               *bool  `json:"identified"`
			AutoEligible             *bool  `json:"autoEligible"`
		} `json:"build"`
	} `json:"cases"`
}

func TestPaymentValidationVectors(t *testing.T) {
	path := os.Getenv("PAYMENT_VALIDATION_VECTORS")
	if path == "" {
		t.Skip("PAYMENT_VALIDATION_VECTORS not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var vectors paymentVectorFile
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, tc := range vectors.Cases {
		structuralErr := validateTypedPaymentParams(tc.Params)
		if (tc.SDK == "ok") != (structuralErr == nil) {
			t.Fatalf("%s: structural expected %s, err=%v", tc.Name, tc.SDK, structuralErr)
		}
		ctx := typedPaymentContext{Network: tc.Build.Network, WalletPublicKeyHex: vectors.WalletPublicKeyHex, Origin: "https://example.com"}
		if tc.Build.CurrentHeight != nil {
			ctx.CurrentHeight = *tc.Build.CurrentHeight
			ctx.HeightKnown = true
		}
		if tc.Build.TrustedPublisherPublicKeyHex != nil {
			ctx.TrustedPublisherPublicKeyHex = *tc.Build.TrustedPublisherPublicKeyHex
		}
		parsed, buildErr := parseTypedPayment(tc.Params, ctx)
		if (tc.Build.Expect == "ok") != (buildErr == nil) {
			t.Fatalf("%s: build expected %s, err=%v", tc.Name, tc.Build.Expect, buildErr)
		}
		if buildErr != nil {
			continue
		}
		if tc.Build.Verified != nil {
			got := parsed.QuotePlan != nil && parsed.QuotePlan.Verified
			if got != *tc.Build.Verified {
				t.Fatalf("%s: verified expected %v, got %v", tc.Name, *tc.Build.Verified, got)
			}
		}
		if tc.Build.Identified != nil && parsed.Interpretation.Identified != *tc.Build.Identified {
			t.Fatalf("%s: identified expected %v, got %v", tc.Name, *tc.Build.Identified, parsed.Interpretation.Identified)
		}
		if tc.Build.AutoEligible != nil && parsed.Interpretation.AutoEligibleByProtocol != *tc.Build.AutoEligible {
			t.Fatalf("%s: autoEligible expected %v, got %v", tc.Name, *tc.Build.AutoEligible, parsed.Interpretation.AutoEligibleByProtocol)
		}
	}
}

// 钱包参与多签：与浏览器一致，业务不可认定且不具备自动资格（CLI 仍逐笔人工）。
func TestMultisigWalletParticipation(t *testing.T) {
	walletPub := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	parsed, err := parseTypedPayment(map[string]any{
		"clientRequestId": "inline-multisig",
		"outputs":         []any{map[string]any{"type": "multisig", "amount": float64(5), "threshold": float64(1), "publicKeys": []any{walletPub}}},
	}, typedPaymentContext{Network: "main", WalletPublicKeyHex: walletPub, Origin: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Interpretation.Identified || parsed.Interpretation.AutoEligibleByProtocol {
		t.Fatalf("wallet-participating multisig must not be identified/auto-eligible: %+v", parsed.Interpretation)
	}
}
