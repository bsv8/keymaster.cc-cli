package daemon

import (
	"context"

	"github.com/bsv8/bitcoin-libp2p/signer"
	"github.com/bsv8/keymaster.cc-bitfs/arbitration"
	"github.com/bsv8/keymaster.cc-cli/internal/appconfig"
	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
	"github.com/bsv8/keymaster.cc-cli/internal/ssp"
)

type runtimeServices struct {
	SatSuppliers        []appconfig.Supplier
	ArbitrationServices []arbitration.Endpoint
}

func resolveServices(info appconfig.Info, settings appconfig.Settings) (runtimeServices, error) {
	gateway, err := servicecatalog.SatSupplier(info.BsvNetwork)
	if err != nil {
		return runtimeServices{}, err
	}
	endpoints, replaced, err := servicecatalog.Arbitration(info.BsvNetwork)
	if err != nil {
		return runtimeServices{}, err
	}
	out := runtimeServices{
		SatSuppliers: []appconfig.Supplier{{ID: appconfig.DefaultSupplierID, Name: gateway.Name,
			PublicKeyHex: gateway.PublicKeyHex, Multiaddrs: gateway.Multiaddrs, Enabled: true}},
		ArbitrationServices: endpoints,
	}
	for _, supplier := range settings.Services.SatSuppliers {
		if supplier.ID != appconfig.DefaultSupplierID {
			out.SatSuppliers = append(out.SatSuppliers, supplier)
		}
	}
	if !replaced {
		out.ArbitrationServices = append(out.ArbitrationServices, settings.Services.ArbitrationServices...)
	}
	// A code-owned default is not a forced publisher: the first enabled
	// custom gateway keeps its configured priority and the built-in gateway
	// stays as a supplement. Download and sell loops always dial the first
	// enabled entry, so without this the custom (and e2e local) supplier
	// would never be used.
	for _, configured := range settings.Services.SatSuppliers {
		if !configured.Enabled {
			continue
		}
		if configured.ID != appconfig.DefaultSupplierID {
			for i := 1; i < len(out.SatSuppliers); i++ {
				if out.SatSuppliers[i].ID == configured.ID {
					selected := out.SatSuppliers[i]
					copy(out.SatSuppliers[1:i+1], out.SatSuppliers[:i])
					out.SatSuppliers[0] = selected
					break
				}
			}
		}
		break
	}
	return out, nil
}

func loadRuntimeServices(info appconfig.Info, settings appconfig.Settings) (runtimeServices, error) {
	return resolveServices(info, settings)
}

func dialSSP(ctx context.Context, gateway string, s signer.Signer) (*ssp.Client, error) {
	return ssp.Dial(ctx, ssp.Options{Gateway: gateway, Signer: s})
}

func sspPublish(c *ssp.Client) func(ctx context.Context, channel string, contentJSON []byte) error {
	return func(ctx context.Context, channel string, contentJSON []byte) error {
		_, err := c.Publish(ctx, channel, contentJSON)
		return err
	}
}
