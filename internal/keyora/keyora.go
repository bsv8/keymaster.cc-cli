// Package keyora claims the KeyHold password from the local Keyora Agent.
package keyora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const secretName = "WALLET_PASSWORD"

type Source struct {
	Socket    string
	TokenFile string
}

type approval struct {
	ID    string `json:"request_id"`
	State string `json:"state"`
}

// Unlock never retries a claim or sends the token to a redirect target.
func (s Source) Unlock(ctx context.Context, unlock func(string) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	file, err := os.Open(s.TokenFile)
	if err != nil {
		return fmt.Errorf("读取 Keyora 应用令牌: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("Keyora 令牌必须是仅属主可读的普通文件")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 8193))
	defer clear(raw)
	token := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 8192 || token == "" || strings.ContainsAny(token, " \r\n\t") {
		return errors.New("Keyora 应用令牌无效")
	}
	client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", s.Socket)
		},
	}}
	defer client.CloseIdleConnections()
	request := func(path string, out any) error {
		method, want := http.MethodGet, http.StatusOK
		var body io.Reader
		if path == "" {
			method, want = http.MethodPost, http.StatusAccepted
			data, _ := json.Marshal(map[string][]string{"keys": {secretName}})
			body = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://localhost/v1/requests"+path, body)
		if err != nil {
			return errors.New("Keyora 请求地址无效")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Cache-Control", "no-store")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("无法连接 Keyora Agent 或请求超时，请检查 Socket 和 Agent 状态")
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			return fmt.Errorf("Keyora %s 请求失败 (HTTP %d)", method, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		defer clear(data)
		if err != nil || len(data) > 1<<20 || json.Unmarshal(data, out) != nil {
			return errors.New("Keyora 响应不完整或格式错误")
		}
		return nil
	}
	var state approval
	if err := request("", &state); err != nil {
		return err
	}
	if state.ID == "" || state.ID == "." || state.ID == ".." {
		return errors.New("Keyora 未返回有效申请编号")
	}
	id := state.ID
	path := "/" + url.PathEscape(id)
	for state.State == "pending" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
		state = approval{}
		if err := request(path, &state); err != nil {
			return err
		}
		if state.ID != id {
			return errors.New("Keyora 申请编号不匹配")
		}
	}
	if state.State != "approved" {
		return errors.New("Keyora 申请未获批准或已失效")
	}
	var batch struct {
		Secrets []struct{ Key, Value string } `json:"secrets"`
	}
	if err := request(path+"/secrets", &batch); err != nil {
		return err
	}
	if len(batch.Secrets) != 1 || batch.Secrets[0].Key != secretName || batch.Secrets[0].Value == "" {
		return errors.New("Keyora 未返回 WALLET_PASSWORD")
	}
	return unlock(batch.Secrets[0].Value)
}
