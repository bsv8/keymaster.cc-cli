package streamseed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"regexp"
	"time"

	"github.com/bsv8/StreamSeed/manifest"
	"github.com/bsv8/keymaster.cc-cli/connectenvelope"
	"github.com/fxamacker/cbor/v2"
)

var liveSessionPattern = regexp.MustCompile(`^live_[A-Za-z0-9_-]{1,96}$`)
var txidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Aunel is the author-scoped session used by the daemon for one live publication.
type Aunel struct {
	origin *url.URL
	http   *http.Client
}

func NewAunel(origin string) (*Aunel, error) {
	u, err := url.Parse(origin)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || ip.IsLoopback()
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(u.Scheme == "http" && loopback)) {
		return nil, fmt.Errorf("Aunel 地址必须是 HTTPS origin 或本机 HTTP origin")
	}
	u.Path = ""
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &Aunel{origin: u, http: &http.Client{
		Jar: jar, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (a *Aunel) request(ctx context.Context, method, endpoint, mediaType string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.origin.String()+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Origin", a.origin.String())
	if mediaType != "" {
		req.Header.Set("Content-Type", mediaType)
	}
	response, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("Aunel %s %s: HTTP %d", method, endpoint, response.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(out); err != nil {
		return fmt.Errorf("无效的 Aunel 响应: %w", err)
	}
	return nil
}

func (a *Aunel) json(ctx context.Context, method, endpoint string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return a.request(ctx, method, endpoint, "application/json", data, out)
}

func (a *Aunel) Login(ctx context.Context, privateKey, publicKey []byte, network string) error {
	var challengeReply struct{ Challenge string }
	if err := a.json(ctx, "POST", "/api/session/challenge", nil, &challengeReply); err != nil {
		return err
	}
	challenge, err := hex.DecodeString(challengeReply.Challenge)
	if err != nil || len(challenge) != 32 {
		return fmt.Errorf("Aunel 登录挑战无效")
	}
	mode, err := cbor.CanonicalEncOptions().EncMode()
	if err != nil {
		return err
	}
	envelope, err := mode.Marshal([]any{"keymaster.connect.login-proof.v1", a.origin.String(), publicKey, network, challenge})
	if err != nil {
		return err
	}
	signature, err := connectenvelope.SignCompact(privateKey, envelope)
	if err != nil {
		return err
	}
	return a.json(ctx, "POST", "/api/session", map[string]string{
		"envelope": hex.EncodeToString(envelope), "signature": hex.EncodeToString(signature),
	}, nil)
}

// Register creates a single-video-track session, uploads its manifest and binds the
// exact ProgramInfo bytes that the daemon will deliver to viewers.
func (a *Aunel) Register(ctx context.Context, publisher *Publisher, width, height int) (string, string, error) {
	var reply struct{ SessionID string }
	if err := a.json(ctx, "POST", "/api/live/sessions", nil, &reply); err != nil {
		return "", "", err
	}
	if !liveSessionPattern.MatchString(reply.SessionID) {
		return "", "", fmt.Errorf("Aunel 直播会话 ID 无效")
	}
	info := publisher.Program.Info()
	encoded, err := manifest.Encode(manifest.ProgramManifest{
		Schema: "bsv8.program-manifest", Version: 1, Kind: "live", Title: info.Name, Description: info.Description,
		Cover:  manifest.Cover{MediaType: info.CoverMediaType, Data: info.CoverBytes},
		Source: &manifest.LiveSource{Transport: "streamseed", SessionID: reply.SessionID},
		Tracks: &manifest.LiveTracks{
			Video: []manifest.LiveVideo{{ID: "video", Width: width, Height: height}},
			Audio: []manifest.LiveAudio{}, Subtitles: []manifest.LiveSubtitle{},
		},
	})
	if err != nil {
		return "", "", err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(encoded))
	var uploaded struct{ Digest string }
	if err := a.request(ctx, "POST", "/api/manifests", "application/cbor", encoded, &uploaded); err != nil {
		return "", "", err
	}
	if uploaded.Digest != digest {
		return "", "", fmt.Errorf("Aunel 返回的节目单摘要不符")
	}
	if err := a.json(ctx, "PUT", sessionPath(reply.SessionID, "tracks/video"), struct {
		StreamID string `json:"streamId"`
		Program  []byte `json:"programCborBase64"`
	}{publisher.Program.StreamID().Hex(), publisher.Program.Bytes()}, nil); err != nil {
		return "", "", err
	}
	return reply.SessionID, digest, nil
}

func (a *Aunel) Start(ctx context.Context, sessionID string) error {
	return a.json(ctx, "POST", sessionPath(sessionID, "start"), nil, nil)
}

func (a *Aunel) End(ctx context.Context, sessionID, nodeID, seedHash string) error {
	if err := a.json(ctx, "POST", sessionPath(sessionID, "end"), nil, nil); err != nil {
		return err
	}
	return a.json(ctx, "POST", sessionPath(sessionID, "archive-ready"), map[string][]map[string]string{
		"tracks": {{"trackId": "video", "endNodeId": nodeID, "endNodeSeedHash": seedHash}},
	}, nil)
}

func (a *Aunel) WatchURL(network, txid string) (string, error) {
	if (network != "main" && network != "test") || !txidPattern.MatchString(txid) {
		return "", fmt.Errorf("无效的节目交易定位")
	}
	return a.origin.String() + path.Join("/watch", network, txid), nil
}

func sessionPath(sessionID, action string) string {
	return path.Join("/api/live/sessions", sessionID, action)
}
