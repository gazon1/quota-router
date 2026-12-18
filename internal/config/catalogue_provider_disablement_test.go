package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCatalogueKeepsModelsForDisabledProvider(t *testing.T) {
	cfg := Default()
	disabled := false
	cfg.Providers = map[string]Provider{
		"p": {Enabled: &disabled},
		"q": {},
	}
	cfg.Catalogue.Aliases = map[string]Model{
		"off": {Model: "p/off"},
		"on":  {Model: "q/on"},
	}

	cat := cfg.RuntimeCatalogue()
	assert.Contains(t, cat.ModelAliases, "on")
	assert.Contains(t, cat.ModelAliases, "off")
	assert.False(t, cat.ProviderEnabled("p"))
	assert.True(t, cat.ProviderEnabled("q"))
}
