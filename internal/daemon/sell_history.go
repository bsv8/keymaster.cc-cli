package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv8/BitFSProtocol/content"
	"github.com/bsv8/BitFSProtocol/pool"
	"github.com/bsv8/BitFSProtocol/wire"
	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/store"
)

// sellSessionMeta 与卖方会话 meta.json 的已发布字段镜像；刻意不读取
// FilePath（宿主绝对路径不经 API 暴露）。
type sellSessionMeta struct {
	SessionID         string `json:"sessionId"`
	SeedHash          string `json:"seedHash"`
	RootID            string `json:"rootId"`
	RelativePath      string `json:"relativePath"`
	ExpiresAt         int64  `json:"expiresAt"`
	MaxBlocksPerBatch uint64 `json:"maxBlocksPerBatch"`
}

func (d *Daemon) opSellSessionsList(ctx context.Context) (any, *kmapi.ErrorDetail) {
	if e := d.needInit(); e != nil {
		return nil, e
	}
	st, err := store.Open(d.layout.SessionsDir)
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	sessions, err := listSellSessions(st, time.Now())
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	return kmapi.SellSessionsView{Sessions: sessions}, nil
}

func sellStat(st *store.Store, name string) (int64, uint64, bool) {
	info, err := os.Stat(filepath.Join(st.Root(), filepath.FromSlash(name)))
	if err != nil {
		return 0, 0, false
	}
	return info.ModTime().UnixMilli(), uint64(info.Size()), true
}

// listSellSessions 只读枚举卖方会话与交付：免费交付为池外零金额交付，
// 付费交付以 payments/<authorizationID>.bin 是否落盘区分已收款/待付款；
// 金额只取 Kind1 报价条款与开池资金交易中的池输出，解析失败留空不猜测。
func listSellSessions(st *store.Store, now time.Time) ([]kmapi.SellSessionView, error) {
	names, err := st.List("sessions")
	if err != nil {
		return nil, err
	}
	type sessionAcc struct {
		deliveries map[string]*kmapi.SellDeliveryView
		paid       map[string]bool
		closed     bool
	}
	accs := map[string]*sessionAcc{}
	accFor := func(id string) *sessionAcc {
		a, ok := accs[id]
		if !ok {
			a = &sessionAcc{deliveries: map[string]*kmapi.SellDeliveryView{}, paid: map[string]bool{}}
			accs[id] = a
		}
		return a
	}
	for _, name := range names {
		parts := strings.Split(name, "/")
		if len(parts) < 3 || parts[0] != "sessions" {
			continue
		}
		acc := accFor(parts[1])
		switch {
		case parts[2] == "close-transaction.bin" && len(parts) == 3:
			acc.closed = true
		case parts[2] == "payments" && len(parts) == 4:
			acc.paid[strings.TrimSuffix(parts[3], ".bin")] = true
		case parts[2] == "deliveries" && len(parts) == 5:
			did := parts[3]
			d, ok := acc.deliveries[did]
			if !ok {
				d = &kmapi.SellDeliveryView{ID: did}
				acc.deliveries[did] = d
			}
			if ms, size, ok := sellStat(st, name); ok {
				if parts[4] == "kind6.bin" {
					d.DeliveredAt, d.ContentBytes = ms, &size
				} else if d.DeliveredAt == 0 {
					d.DeliveredAt = ms
				}
			}
		}
	}

	sessions := make([]kmapi.SellSessionView, 0, len(accs))
	for id, acc := range accs {
		raw, err := st.Load("sessions/" + id + "/meta.json")
		if err != nil {
			continue
		}
		var meta sellSessionMeta
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		createdAt, _, _ := sellStat(st, "sessions/"+id+"/meta.json")
		seedPrice, blockPrice, tailPrice := "", "", ""
		if quoteRaw, err := st.Load("sessions/" + id + "/quote.bin"); err == nil {
			seedPrice, blockPrice, tailPrice = sellQuoteAmounts(quoteRaw)
		}
		deliveries := make([]kmapi.SellDeliveryView, 0, len(acc.deliveries))
		for did, d := range acc.deliveries {
			if strings.HasPrefix(did, "free-") {
				d.Kind, d.State = "free", "delivered"
			} else {
				d.Kind = "paid"
				if acc.paid[did] {
					d.State = "paid"
				} else {
					d.State = "pending-payment"
				}
			}
			if d.DeliveredAt == 0 {
				d.DeliveredAt = createdAt
			}
			deliveries = append(deliveries, *d)
		}
		sort.Slice(deliveries, func(i, j int) bool {
			if deliveries[i].DeliveredAt != deliveries[j].DeliveredAt {
				return deliveries[i].DeliveredAt > deliveries[j].DeliveredAt
			}
			return deliveries[i].ID < deliveries[j].ID
		})
		state := "active"
		if acc.closed {
			state = "closed"
		} else if meta.ExpiresAt > 0 && meta.ExpiresAt*1000 <= now.UnixMilli() {
			state = "expired"
		}
		var rootID *string
		if meta.RootID != "" {
			rootID = &meta.RootID
		}
		sessions = append(sessions, kmapi.SellSessionView{
			SessionID: id, SeedHash: meta.SeedHash, RootID: rootID,
			RelativePath: meta.RelativePath, CreatedAt: createdAt,
			ExpiresAt: meta.ExpiresAt * 1000, State: state,
			MaxBlocksPerBatch: meta.MaxBlocksPerBatch,
			SeedPrice: seedPrice, BlockPrice: blockPrice, TailPrice: tailPrice,
			PoolAmount: sellPoolAmount(st, id), Deliveries: deliveries,
		})
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].CreatedAt != sessions[j].CreatedAt {
			return sessions[i].CreatedAt > sessions[j].CreatedAt
		}
		return sessions[i].SessionID < sessions[j].SessionID
	})
	return sessions, nil
}

func sellQuoteAmounts(raw []byte) (seed, block, tail string) {
	payload := raw
	if artifact, err := wire.ParseAs(wire.FileQuote, raw); err == nil {
		payload = artifact.Bytes()
	}
	signed, err := content.DecodeSignedFileQuote(payload)
	if err != nil {
		signed, err = content.DecodeSignedFileQuote(raw)
		if err != nil {
			return "", "", ""
		}
	}
	terms, err := content.DecodeFileQuoteTerms(signed.FileQuoteTermsCBOR)
	if err != nil {
		return "", "", ""
	}
	return strconv.FormatUint(terms.SeedPriceSatoshis, 10),
		strconv.FormatUint(terms.FullBlockPriceSatoshis, 10),
		strconv.FormatUint(terms.TailPriceSatoshis, 10)
}

// sellPoolAmount 从开池资金交易中找出池输出：其锁定脚本可被仲裁池解析。
func sellPoolAmount(st *store.Store, sessionID string) string {
	raw, err := st.Load("sessions/" + sessionID + "/opening.cbor")
	if err != nil {
		return ""
	}
	proof, err := pool.DecodeOpeningProof(raw)
	if err != nil {
		return ""
	}
	funding := proof.FundingTransactionRaw
	if len(funding) == 0 {
		funding, _ = st.Load("sessions/" + sessionID + "/funding-transaction.bin")
	}
	if len(funding) == 0 {
		return ""
	}
	tx, err := transaction.NewTransactionFromBytes(funding)
	if err != nil {
		return ""
	}
	for _, out := range tx.Outputs {
		if out == nil || out.LockingScript == nil {
			continue
		}
		if _, err := pool.ParseArbitratedPoolLockingScript(out.LockingScript.Bytes()); err == nil {
			return strconv.FormatUint(out.Satoshis, 10)
		}
	}
	return ""
}
