package mapv1

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func TestVector(t *testing.T) {
	author := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	content := strings.Repeat("ab", 32)
	script, err := BuildScript(PublicationData{Type: "post", Format: "text/markdown", Content: content}, author, PlaceholderSignature)
	if err != nil {
		t.Fatal(err)
	}
	if len(script) != 383 {
		t.Fatalf("script bytes = %d, want 383", len(script))
	}
	txidBytes := make([]byte, 32)
	for i := range txidBytes {
		txidBytes[i] = byte(i)
	}
	tx := TemplateTx{
		Version:  1,
		Inputs:   []TemplateInput{{TxidHexDisplay: hex.EncodeToString(txidBytes), Vout: 2, Sequence: 0xfffffffe}},
		Outputs:  []TemplateOutput{{Amount: 0, Script: script}},
		LockTime: 0,
	}
	template, err := BuildTemplate(tx)
	if err != nil {
		t.Fatal(err)
	}
	if len(template) != 445 {
		t.Fatalf("template bytes = %d, want 445", len(template))
	}
	sum := sha256.Sum256(template)
	if got := hex.EncodeToString(sum[:]); got != "78d519c4c119164c2b80dbfb4b310753ff2951688d0029b2f29028daaf1e4705" {
		t.Fatalf("SHA256(T) = %s", got)
	}
	mainDigest, _ := Digest(template, "main")
	if got := hex.EncodeToString(mainDigest[:]); got != "ee69c67e8177eeac0af02debb7e16039c645563857fdca2a5fca4429ddc7c98f" {
		t.Fatalf("mainDigest = %s", got)
	}
	testDigest, _ := Digest(template, "test")
	if got := hex.EncodeToString(testDigest[:]); got != "560d3334ef7364b88e699e7e5f7fda0411ebbf649b259b69c1bb55193585b97c" {
		t.Fatalf("testDigest = %s", got)
	}
}

func TestSignVerifyRoundtrip(t *testing.T) {
	privBytes := make([]byte, 32)
	for i := range privBytes {
		privBytes[i] = 7
	}
	priv := secp.PrivKeyFromBytes(privBytes)
	author := hex.EncodeToString(priv.PubKey().SerializeCompressed())
	data := PublicationData{Type: "reply", Format: "text/plain", Content: strings.Repeat("cd", 32), Father: strings.Repeat("ef", 32)}
	placeholder, err := BuildScript(data, author, PlaceholderSignature)
	if err != nil {
		t.Fatal(err)
	}
	txid := strings.Repeat("11", 32)
	tx := TemplateTx{Version: 2, Inputs: []TemplateInput{{TxidHexDisplay: txid, Vout: 1, Sequence: 0xfffffffd}}, Outputs: []TemplateOutput{{Amount: 0, Script: placeholder}}, LockTime: 0}
	template, err := BuildTemplate(tx)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(template, "main")
	sigHex, err := SignDigest(privBytes, digest)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := BuildScript(data, author, sigHex)
	if err != nil {
		t.Fatal(err)
	}
	tx.Outputs[0].Script = signed
	if !Verify(tx, "main") {
		t.Fatal("verify failed")
	}
	tx.Outputs[0].Script = placeholder
	if Verify(tx, "main") {
		t.Fatal("placeholder must not verify")
	}
}
