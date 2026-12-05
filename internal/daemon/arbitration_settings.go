package daemon

import (
	"context"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-bitfs/arbitration"
	libp2p "github.com/libp2p/go-libp2p"
)

func (d *Daemon) arbitrationSettingsEndpoints() ([]arbitration.Endpoint, *kmapi.ErrorDetail) {
	info, settings, err := d.store.Snapshot()
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	services, err := loadRuntimeServices(info, settings)
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	return services.ArbitrationServices, nil
}

func (d *Daemon) testArbitrationService(ctx context.Context, request kmapi.ArbitrationTestRequest) (kmapi.ArbitrationFeeInfo, *kmapi.ErrorDetail) {
	if problem := d.needUnlocked(); problem != nil {
		return kmapi.ArbitrationFeeInfo{}, problem
	}
	endpoints, problem := d.arbitrationSettingsEndpoints()
	if problem != nil {
		return kmapi.ArbitrationFeeInfo{}, problem
	}
	for _, endpoint := range endpoints {
		if endpoint.PublicKeyHex == request.PublicKeyHex && endpoint.Address == request.Address {
			return queryArbitrationFee(ctx, endpoint)
		}
	}
	return kmapi.ArbitrationFeeInfo{}, errDetail(kmapi.ErrNotFound, "当前钱包未配置此仲裁服务")
}

func queryArbitrationFee(ctx context.Context, endpoint arbitration.Endpoint) (kmapi.ArbitrationFeeInfo, *kmapi.ErrorDetail) {
	// 设置查询没有买卖任务，用临时出站 Host，避免启动卖方监听或动用钱包密钥。
	host, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		return kmapi.ArbitrationFeeInfo{}, errDetail(kmapi.ErrInternal, err.Error())
	}
	defer host.Close()

	client := arbitration.Client{Host: host}
	info, err := client.Query(ctx, endpoint)
	if err != nil {
		return kmapi.ArbitrationFeeInfo{}, errDetail(kmapi.ErrInternal, err.Error())
	}
	return kmapi.ArbitrationFeeInfo{
		Unit: "content-item", BaseSat: info.BaseSat, PerItemSat: info.PerItemSat, RetentionSeconds: info.RetentionSeconds,
	}, nil
}
