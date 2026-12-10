package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCatalogueSkipsModelsForDisabledProvider(t *testing.T) {
	cfg := Default()
	disabled := false
	cfg.Providers = map[string]Provider{
		"p": {Enabled: &disabled},
		"q": {},
	}
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"off": {Model: "p/off"},
		"on":  {Model: "q/on"},
	}

	cat := cfg.Catalogue()
	assert.Contains(t, cat.ModelAliases, "on")
	assert.NotContains(t, cat.ModelAliases, "off")
}
