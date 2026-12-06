package config

import (
	"fmt"

	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
)

// RuntimeServices resolves code-owned main/test defaults plus explicit custom
// entries. Dev overrides are process-local, never saved into config.json.
// Dev is a deployment mode, not a wallet network.
func (c *Config) RuntimeServices() (Services, error) {
	gateway, err := servicecatalog.SatSupplier(string(c.BsvNetwork))
	if err != nil {
		return Services{}, err
	}
	endpoints, replaced, err := servicecatalog.Arbitration(string(c.BsvNetwork))
	if err != nil {
		return Services{}, err
	}
	services := Services{
		SatSuppliers: []Supplier{{ID: DefaultSupplierID, Name: gateway.Name,
			PublicKeyHex: gateway.PublicKeyHex, Multiaddrs: gateway.Multiaddrs, Enabled: true}},
		ArbitrationServices: endpoints,
	}
	for _, supplier := range c.Services.SatSuppliers {
		if supplier.ID != DefaultSupplierID {
			services.SatSuppliers = append(services.SatSuppliers, supplier)
		}
	}
	if !replaced {
		services.ArbitrationServices = append(services.ArbitrationServices, c.Services.ArbitrationServices...)
	}
	keys := map[string]bool{}
	for _, endpoint := range services.ArbitrationServices {
		if _, err := endpoint.AddressInfo(); err != nil {
			return Services{}, err
		}
		if keys[endpoint.PublicKeyHex] {
			return Services{}, fmt.Errorf("仲裁目录公钥重复: %s", endpoint.PublicKeyHex)
		}
		keys[endpoint.PublicKeyHex] = true
	}
	// A code-owned default is not a forced publisher: preserve the existing
	// explicit choice of a custom gateway (first enabled configured entry).
	// Dev replaces the default identity only, just as in the browser wallet.
	for _, configured := range c.Services.SatSuppliers {
		if !configured.Enabled {
			continue
		}
		if configured.ID != DefaultSupplierID {
			for i := 1; i < len(services.SatSuppliers); i++ {
				if services.SatSuppliers[i].ID == configured.ID {
					selected := services.SatSuppliers[i]
					copy(services.SatSuppliers[1:i+1], services.SatSuppliers[:i])
					services.SatSuppliers[0] = selected
					break
				}
			}
		}
		break
	}
	return services, nil
}

// RuntimeArbiterPublicKeys always includes directory identities in seller
// quotes. Additional explicitly accepted keys remain available, as in wallet.
func (c *Config) RuntimeArbiterPublicKeys() ([]string, error) {
	services, err := c.RuntimeServices()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(services.ArbitrationServices)+len(c.Server.ArbiterPublicKeys))
	seen := map[string]bool{}
	for _, endpoint := range services.ArbitrationServices {
		seen[endpoint.PublicKeyHex] = true
		keys = append(keys, endpoint.PublicKeyHex)
	}
	for _, key := range c.Server.ArbiterPublicKeys {
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys, nil
}
