package streamseed

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv8/keymaster.cc-cli/connectenvelope"
)

// PublicationScript builds the same signed MAP output used by Aunel's web publishing path.
func (a *Aunel) PublicationScript(privateKey []byte, author, network, digest string) (*script.Script, error) {
	if !txidPattern.MatchString(digest) {
		return nil, fmt.Errorf("节目单摘要无效")
	}
	output := script.NewFromBytes([]byte{script.OpFALSE, script.OpRETURN})
	if err := output.AppendPushDataStrings([]string{
		"1PuQa7K62MiKCtssSLKy1kh56WWU7MtUR5", "SET", "app", "keymaster",
		"author", author, "type", "post", "format", "application/cbor", "content", digest,
	}); err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	envelope, signature, err := connectenvelope.BuildIntentSigned(privateKey, hex.EncodeToString(id), a.origin.String(),
		now, now+300, "发布直播节目", "application/vnd.keymaster.publish-map", output.Bytes(), author, network)
	if err != nil {
		return nil, err
	}
	if err := output.AppendPushDataStrings([]string{"signature", hex.EncodeToString(append(envelope, signature...))}); err != nil {
		return nil, err
	}
	return output, nil
}
