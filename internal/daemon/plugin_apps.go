package daemon

import (
	"context"
	"encoding/json"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/WebLoom/go/webloom"
)

// appsAPIPlugin 把正式 API 方法归到业务单元；不改变原有业务校验与资金责任。
func (d *Daemon) appsAPIPlugin() webloom.Plugin {
	return apiPlugin("apps", map[string]apiHandler{
		kmapi.MethodConnectLaunchIssue: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectLaunchIssueRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			res, perr := d.opConnectLaunchIssue(ctx, p)
			return res, nil, perr
		},
		kmapi.MethodConnectLauncherList: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			res, perr := d.opConnectLauncherList(ctx)
			return res, nil, perr
		},
		kmapi.MethodConnectLauncherRemove: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectLauncherRemoveRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			res, perr := d.opConnectLauncherRemove(ctx, p)
			return res, nil, perr
		},
		kmapi.MethodConnectFilesPrepare: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectFilesPrepareRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			return d.opConnectFilesPrepare(ctx, p, attachments)
		},
		kmapi.MethodConnectFilesChunk: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectFilesChunkRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			return d.opConnectFilesChunk(ctx, p)
		},
		kmapi.MethodConnectFilesFinish: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectFilesFinishRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			res, perr := d.opConnectFilesFinish(ctx, p)
			return res, nil, perr
		},
		kmapi.MethodConnectFilesAbort: func(ctx context.Context, params json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
			var p kmapi.ConnectFilesAbortRequest
			if err := decodeStrict(params, &p); err != nil {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "参数非法")
			}
			res, perr := d.opConnectFilesAbort(ctx, p)
			return res, nil, perr
		},
	})
}
