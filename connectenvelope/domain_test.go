package connectenvelope

import (
	"encoding/json"
	"strings"
	"testing"
)

func domainIntentBytes(t *testing.T, intent map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestClassifyDomainIntent(t *testing.T) {
	pub := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	base := func() map[string]any {
		return map[string]any{
			"requestId": "r1", "service": "https://domain.example", "method": "POST", "path": "/v1/names/alice/transfer",
			"input": map[string]any{"expectedRevision": 2, "newOwnerPublicKeyHex": pub},
		}
	}
	if got := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, base()), "main", []string{"https://domain.example"}); got.Kind != "known" {
		t.Fatalf("valid transfer = %+v", got)
	}
	badService := base()
	badService["service"] = "not-a-service"
	if got := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, badService), "main", []string{"https://domain.example"}); got.Kind != "invalid" {
		t.Fatalf("bad service = %+v", got)
	}
	badPub := base()
	badPub["input"] = map[string]any{"expectedRevision": 2, "newOwnerPublicKeyHex": "02" + strings.Repeat("ff", 32)}
	if got := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, badPub), "main", []string{"https://domain.example"}); got.Kind != "invalid" {
		t.Fatalf("invalid point pubkey = %+v", got)
	}
	missing := base()
	missing["input"] = map[string]any{"expectedRevision": 2}
	if got := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, missing), "main", []string{"https://domain.example"}); got.Kind != "invalid" {
		t.Fatalf("missing field = %+v", got)
	}
	unknown := base()
	unknown["path"] = "/v1/unknown"
	if got := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, unknown), "main", []string{"https://domain.example"}); got.Kind != "unknown" {
		t.Fatalf("unknown path = %+v", got)
	}
	unrelated := base()
	unrelated["service"] = "https://unrelated.example"
	gotUnrelated := ClassifyDomainIntent(DomainIntentContentType, domainIntentBytes(t, unrelated), "main", []string{"https://domain.example"})
	if gotUnrelated.Kind != "unknown" || gotUnrelated.Service != "https://unrelated.example" || gotUnrelated.Action == "" {
		t.Fatalf("unrelated service must be unknown with business facts = %+v", gotUnrelated)
	}
}
