package admin

import (
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/settings"
)

// ConfigView is the explicit wire contract for the effective configuration.
// It deliberately does not serialize config.Config: the loader's structs carry
// koanf tags and no stable JSON contract, and secrets must never be part of a
// browser-facing response.
type ConfigView struct {
	Server        ServerView              `json:"server"`
	LiteLLM       LiteLLMView             `json:"litellm"`
	Providers     map[string]ProviderView `json:"providers"`
	Polling       PollingView             `json:"polling"`
	Routing       RoutingView             `json:"routing"`
	Performance   PerformanceView         `json:"performance"`
	Shadow        ShadowView              `json:"shadow"`
	SQLite        SQLiteView              `json:"sqlite"`
	Observability ObservabilityView       `json:"observability"`
	Admin         AdminView               `json:"admin"`
}

type ServerView struct {
	Addr              string `json:"addr"`
	ShutdownTimeout   string `json:"shutdown_timeout"`
	ReadHeaderTimeout string `json:"read_header_timeout"`
	ReadTimeout       string `json:"read_timeout"`
	WriteTimeout      string `json:"write_timeout"`
	IdleTimeout       string `json:"idle_timeout"`
}

type LiteLLMView struct {
	BaseURL          string               `json:"base_url"`
	DashboardURL     string               `json:"dashboard_url,omitempty"`
	APIKeyConfigured bool                 `json:"api_key_configured"`
	ModelAliases     map[string]ModelView `json:"model_aliases"`
}

type ProviderView struct {
	BaseURL          string `json:"base_url,omitempty"`
	Enabled          bool   `json:"enabled"`
	APIKeyConfigured bool   `json:"api_key_configured"`
}

type ModelView struct {
	Model        string           `json:"model"`
	Deployment   string           `json:"deployment,omitempty"`
	Enabled      bool             `json:"enabled"`
	Provider     string           `json:"provider"`
	ContextLimit int              `json:"context_limit"`
	Capabilities CapabilitiesView `json:"capabilities"`
	Tasks        []string         `json:"tasks"`
	Unavailable  *UnavailableView `json:"unavailable,omitempty"`
}

type CapabilitiesView struct {
	Streaming        string `json:"streaming"`
	ToolCalling      string `json:"tool_calling"`
	StructuredOutput string `json:"structured_output"`
}

type UnavailableView struct {
	Timezone string            `json:"timezone"`
	Windows  []UnavailableSlot `json:"windows"`
}

type UnavailableSlot struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

type PollingView struct {
	Interval       string `json:"interval"`
	RequestTimeout string `json:"request_timeout"`
}

type RoutingView struct {
	Mode              string                         `json:"mode"`
	LowQuotaThreshold float64                        `json:"low_quota_threshold"`
	ReserveFraction   float64                        `json:"reserve_fraction"`
	Providers         map[string]ProviderRoutingView `json:"providers"`
	UnknownQuotaOptIn []string                       `json:"unknown_quota_opt_in"`
}

type ProviderRoutingView struct {
	Priority int            `json:"priority"`
	Models   map[string]int `json:"models"`
}

type PerformanceView struct {
	Enabled             bool    `json:"enabled"`
	Metric              string  `json:"metric"`
	Window              string  `json:"window"`
	MinSamples          int     `json:"min_samples"`
	MaxAge              string  `json:"max_age"`
	MinImprovementMS    float64 `json:"min_improvement_ms"`
	MinImprovementRatio float64 `json:"min_improvement_ratio"`
	SustainedWindow     string  `json:"sustained_window"`
	Cooldown            string  `json:"cooldown"`
}

type ShadowView struct {
	MinObservationDuration    string `json:"min_observation_duration"`
	MinCorrelatedObservations int    `json:"min_correlated_observations"`
}

type SQLiteView struct {
	Path        string        `json:"path"`
	BusyTimeout string        `json:"busy_timeout"`
	Retention   RetentionView `json:"retention"`
}

type RetentionView struct {
	QuotaSnapshots   string `json:"quota_snapshots"`
	ProviderHealth   string `json:"provider_health"`
	UsageRecords     string `json:"usage_records"`
	RoutingDecisions string `json:"routing_decisions"`
}

type ObservabilityView struct {
	Level       string `json:"level"`
	MetricsAddr string `json:"metrics_addr"`
}

type AdminView struct {
	ConfigPath       string `json:"config_path"`
	TokenConfigured  bool   `json:"token_configured"`
	DurableRevisions bool   `json:"durable_revisions"`
}

func configView(c config.Config) ConfigView {
	providers := make(map[string]ProviderView, len(c.Providers))
	for id, p := range c.Providers {
		providers[id] = ProviderView{
			BaseURL:          p.BaseURL,
			Enabled:          p.IsEnabled(),
			APIKeyConfigured: p.APIKey != "",
		}
	}
	models := make(map[string]ModelView, len(c.LiteLLM.ModelAliases))
	for id, m := range c.LiteLLM.ModelAliases {
		models[id] = modelView(m)
	}
	routingProviders := make(map[string]ProviderRoutingView, len(c.Routing.Providers))
	for id, p := range c.Routing.Providers {
		models := make(map[string]int, len(p.Models))
		for alias, priority := range p.Models {
			models[alias] = priority
		}
		routingProviders[id] = ProviderRoutingView{Priority: p.Priority, Models: models}
	}
	return ConfigView{
		Server: ServerView{
			Addr:              c.Server.Addr,
			ShutdownTimeout:   duration(c.Server.ShutdownTimeout),
			ReadHeaderTimeout: duration(c.Server.ReadHeaderTimeout),
			ReadTimeout:       duration(c.Server.ReadTimeout),
			WriteTimeout:      duration(c.Server.WriteTimeout),
			IdleTimeout:       duration(c.Server.IdleTimeout),
		},
		LiteLLM: LiteLLMView{
			BaseURL:          c.LiteLLM.BaseURL,
			DashboardURL:     c.LiteLLM.DashboardURL,
			APIKeyConfigured: c.LiteLLM.APIKey != "",
			ModelAliases:     models,
		},
		Providers: providers,
		Polling: PollingView{
			Interval:       duration(c.Polling.Interval),
			RequestTimeout: duration(c.Polling.RequestTimeout),
		},
		Routing: RoutingView{
			Mode:              string(c.Routing.Mode.OrDefault()),
			LowQuotaThreshold: c.Routing.LowQuotaThreshold,
			ReserveFraction:   c.Routing.ReserveFraction,
			Providers:         routingProviders,
			UnknownQuotaOptIn: append([]string{}, c.Routing.UnknownQuotaOptIn...),
		},
		Performance: PerformanceView{
			Enabled:             c.Performance.Enabled,
			Metric:              c.Performance.Metric,
			Window:              duration(c.Performance.Window),
			MinSamples:          c.Performance.MinSamples,
			MaxAge:              duration(c.Performance.MaxAge),
			MinImprovementMS:    c.Performance.MinImprovementMS,
			MinImprovementRatio: c.Performance.MinImprovementRatio,
			SustainedWindow:     duration(c.Performance.SustainedWindow),
			Cooldown:            duration(c.Performance.Cooldown),
		},
		Shadow: ShadowView{
			MinObservationDuration:    duration(c.Shadow.MinObservationDuration),
			MinCorrelatedObservations: c.Shadow.MinCorrelatedObservations,
		},
		SQLite: SQLiteView{
			Path:        c.SQLite.Path,
			BusyTimeout: duration(c.SQLite.BusyTimeout),
			Retention: RetentionView{
				QuotaSnapshots:   duration(c.SQLite.Retention.QuotaSnapshots),
				ProviderHealth:   duration(c.SQLite.Retention.ProviderHealth),
				UsageRecords:     duration(c.SQLite.Retention.UsageRecords),
				RoutingDecisions: duration(c.SQLite.Retention.RoutingDecisions),
			},
		},
		Observability: ObservabilityView{Level: c.Observability.Level, MetricsAddr: c.Observability.MetricsAddr},
		Admin: AdminView{
			ConfigPath:       c.Admin.ConfigPath,
			TokenConfigured:  c.Admin.Token != "",
			DurableRevisions: c.Admin.ConfigPath != "",
		},
	}
}

func modelView(m config.Model) ModelView {
	out := ModelView{
		Model:        m.Model,
		Deployment:   m.Deployment,
		Enabled:      m.Enabled == nil || *m.Enabled,
		Provider:     settings.Model{Model: m.Model}.Provider(),
		ContextLimit: m.ContextLimit,
		Capabilities: CapabilitiesView{
			Streaming:        string(m.Capabilities.Streaming),
			ToolCalling:      string(m.Capabilities.ToolCalling),
			StructuredOutput: string(m.Capabilities.StructuredOutput),
		},
		Tasks: append([]string{}, m.Tasks...),
	}
	if m.Unavailable != nil {
		out.Unavailable = &UnavailableView{Timezone: m.Unavailable.Timezone, Windows: []UnavailableSlot{}}
		for _, w := range m.Unavailable.Windows {
			out.Unavailable.Windows = append(out.Unavailable.Windows, UnavailableSlot{
				Days:  append([]string{}, w.Days...),
				Start: w.Start,
				End:   w.End,
			})
		}
	}
	return out
}

func duration(d time.Duration) string { return d.String() }
