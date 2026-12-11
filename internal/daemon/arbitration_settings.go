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

func (d *Daemon) testArbitrationService(ctx context.Context, request kmapi.ArbitrationTestRequest) (kmapi.ArbitrationConnectionStatus, *kmapi.ErrorDetail) {
	if problem := d.needUnlocked(); problem != nil {
		return kmapi.ArbitrationConnectionStatus{}, problem
	}
	endpoints, problem := d.arbitrationSettingsEndpoints()
	if problem != nil {
		return kmapi.ArbitrationConnectionStatus{}, problem
	}
	for _, endpoint := range endpoints {
		if endpoint.PublicKeyHex == request.PublicKeyHex && endpoint.Address == request.Address {
			return checkArbitrationConnection(ctx, endpoint)
		}
	}
	return kmapi.ArbitrationConnectionStatus{}, errDetail(kmapi.ErrNotFound, "当前钱包未配置此仲裁服务")
}

func checkArbitrationConnection(ctx context.Context, endpoint arbitration.Endpoint) (kmapi.ArbitrationConnectionStatus, *kmapi.ErrorDetail) {
	// 设置查询没有买卖任务，用临时出站 Host，避免启动卖方监听或动用钱包密钥。
	host, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		return kmapi.ArbitrationConnectionStatus{}, errDetail(kmapi.ErrInternal, err.Error())
	}
	defer host.Close()

	client := arbitration.Client{Host: host}
	if err := client.Check(ctx, endpoint); err != nil {
		return kmapi.ArbitrationConnectionStatus{}, errDetail(kmapi.ErrInternal, err.Error())
	}
	return kmapi.ArbitrationConnectionStatus{Connected: true}, nil
}
