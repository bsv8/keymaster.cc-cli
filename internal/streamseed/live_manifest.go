package streamseed

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"regexp"
	"sort"
)

var (
	singleMediaSessionPattern = regexp.MustCompile(`^live_[A-Za-z0-9_-]{1,96}$`)
	singleMediaHashPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// encodeSingleMediaManifest 编码单媒体直播节目单。
// 根字段为 schema/version/kind/title/description/cover/source，
// source 恰含 transport/sessionId/streamId，不含 tracks。
// 编码遵循 RFC 8949 §4.2.1：最短整数与长度、确定长度、map 键按规范 CBOR 字节字典序。
func encodeSingleMediaManifest(title, description, coverMediaType string, cover []byte, sessionID, streamID string) ([]byte, error) {
	if len(title) == 0 || len(title) > 1024 || isLiveTitleBlank(title) {
		return nil, fmt.Errorf("直播标题无效")
	}
	if len(description) > 65535 {
		return nil, fmt.Errorf("直播简介无效")
	}
	if coverMediaType != "image/jpeg" && coverMediaType != "image/png" && coverMediaType != "image/webp" {
		return nil, fmt.Errorf("封面类型无效")
	}
	if len(cover) == 0 {
		return nil, fmt.Errorf("封面数据无效")
	}
	if !singleMediaSessionPattern.MatchString(sessionID) {
		return nil, fmt.Errorf("直播会话 ID 无效")
	}
	if !singleMediaHashPattern.MatchString(streamID) {
		return nil, fmt.Errorf("媒体引用无效")
	}
	coverMap := encodeLiveMap(map[string][]byte{
		"mediaType": encodeLiveText(coverMediaType),
		"data":      encodeLiveBytes(cover),
	})
	sourceMap := encodeLiveMap(map[string][]byte{
		"transport": encodeLiveText("streamseed"),
		"sessionId": encodeLiveText(sessionID),
		"streamId":  encodeLiveText(streamID),
	})
	root := encodeLiveMap(map[string][]byte{
		"schema":      encodeLiveText("bsv8.program-manifest"),
		"version":     encodeLiveUint(1),
		"kind":        encodeLiveText("live"),
		"title":       encodeLiveText(title),
		"description": encodeLiveText(description),
		"cover":       coverMap,
		"source":      sourceMap,
	})
	return root, nil
}

func isLiveTitleBlank(value string) bool {
	for _, current := range value {
		switch {
		case current >= 0x0009 && current <= 0x000d,
			current == 0x0020,
			current == 0x0085,
			current == 0x00a0,
			current == 0x1680,
			current >= 0x2000 && current <= 0x200a,
			current == 0x2028,
			current == 0x2029,
			current == 0x202f,
			current == 0x205f,
			current == 0x3000:
			continue
		default:
			return false
		}
	}
	return true
}

type liveMapEntry struct {
	keyBytes []byte
	value    []byte
}

func encodeLiveMap(fields map[string][]byte) []byte {
	entries := make([]liveMapEntry, 0, len(fields))
	for key, value := range fields {
		entries = append(entries, liveMapEntry{keyBytes: encodeLiveText(key), value: value})
	}
	sort.Slice(entries, func(i, j int) bool {
		return bytes.Compare(entries[i].keyBytes, entries[j].keyBytes) < 0
	})
	var out bytes.Buffer
	appendLiveHead(&out, 5, uint64(len(entries)))
	for _, entry := range entries {
		out.Write(entry.keyBytes)
		out.Write(entry.value)
	}
	return out.Bytes()
}

func encodeLiveText(value string) []byte {
	var out bytes.Buffer
	appendLiveHead(&out, 3, uint64(len(value)))
	out.WriteString(value)
	return out.Bytes()
}

func encodeLiveBytes(value []byte) []byte {
	var out bytes.Buffer
	appendLiveHead(&out, 2, uint64(len(value)))
	out.Write(value)
	return out.Bytes()
}

func encodeLiveUint(value uint64) []byte {
	var out bytes.Buffer
	appendLiveHead(&out, 0, value)
	return out.Bytes()
}

func appendLiveHead(out *bytes.Buffer, major byte, value uint64) {
	switch {
	case value < 24:
		out.WriteByte(major<<5 | byte(value))
	case value <= 0xff:
		out.WriteByte(major<<5 | 24)
		out.WriteByte(byte(value))
	case value <= 0xffff:
		out.WriteByte(major<<5 | 25)
		var encoded [2]byte
		binary.BigEndian.PutUint16(encoded[:], uint16(value))
		out.Write(encoded[:])
	case value <= 0xffffffff:
		out.WriteByte(major<<5 | 26)
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], uint32(value))
		out.Write(encoded[:])
	default:
		out.WriteByte(major<<5 | 27)
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], value)
		out.Write(encoded[:])
	}
}
