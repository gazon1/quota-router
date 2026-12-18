package config

import (
	"sort"
)

// sortedAliases returns catalogue aliases in a stable order.
func sortedAliases(models map[string]Model) []string {
	aliases := make([]string, 0, len(models))
	for alias := range models {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}
