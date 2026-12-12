// Package levels finds key price zones of a stock or index and tracks price
// against them.
//
// Levels come from several methods (swing highs and lows, volume profile,
// round numbers, previous day/week/month highs and lows, Fibonacci
// retracements of the last swing, ATR ranges), each run on its own on every
// timeframe (15m, 1h, 4h, daily, weekly). Levels close together are grouped
// into one zone, and a zone is scored 0–100 from its historical reactions,
// the volume traded in it, the swings behind it, its recent reactions and how
// many timeframes agree on it. Daily ATR is the unit of every distance.
package levels

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Weights are the score's factors. They need not add up to 100: the score is
// their weighted average, scaled to 0–100.
type Weights struct {
	Touches    float64 `yaml:"touches"`    // historical touches and reactions
	Volume     float64 `yaml:"volume"`     // volume concentration
	Swing      float64 `yaml:"swing"`      // swing high/low significance
	Recent     float64 `yaml:"recent"`     // recent price reactions
	Confluence float64 `yaml:"confluence"` // multi-timeframe confluence
}

// Config is every tunable of detection, scoring and alerting.
type Config struct {
	Weights Weights `yaml:"weights"`

	ATRPeriod int `yaml:"atr_period"`
	// RangeATR keeps levels within this many daily ATRs of the last price.
	RangeATR float64 `yaml:"range_atr"`
	// SwingATR is each timeframe's zigzag reversal, in that timeframe's ATR.
	SwingATR map[TF]float64 `yaml:"swing_atr"`
	// TFWeight scales a swing's significance by its timeframe.
	TFWeight map[TF]float64 `yaml:"tf_weight"`
	// VPLookback is each timeframe's volume-profile window: sessions of 15m
	// bars for 15m/1h/4h, daily bars for D and W.
	VPLookback  map[TF]int `yaml:"vp_lookback"`
	VPBinATR    float64    `yaml:"vp_bin_atr"`
	VPValueArea float64    `yaml:"vp_value_area"`
	HVNMult     float64    `yaml:"hvn_mult"` // a high-volume node beats the median bin by this much
	PsychATR    float64    `yaml:"psych_atr"`
	FibRatios   []float64  `yaml:"fib_ratios"`

	ClusterATR  float64 `yaml:"cluster_atr"`
	MinWidthATR float64 `yaml:"min_width_atr"`
	MaxWidthATR float64 `yaml:"max_width_atr"`

	// ReactionATR is how far price must move away from a zone, on closes,
	// for a visit to count as a reaction.
	ReactionATR        float64 `yaml:"reaction_atr"`
	TouchesCap         int     `yaml:"touches_cap"`
	RecentHalflifeDays float64 `yaml:"recent_halflife_days"`
	StaleHalflifeDays  float64 `yaml:"stale_halflife_days"`
	StaleFloor         float64 `yaml:"stale_floor"`
	UnprovenCap        float64 `yaml:"unproven_cap"`
	BrokenFactor       float64 `yaml:"broken_factor"`

	ApproachATR   float64       `yaml:"approach_atr"`
	NearATR       float64       `yaml:"near_atr"`
	RejectATR     float64       `yaml:"reject_atr"`
	RearmATR      float64       `yaml:"rearm_atr"`
	Cooldown      time.Duration `yaml:"cooldown"`
	ConfirmTF     TF            `yaml:"confirm_tf"`
	AlertMinScore float64       `yaml:"alert_min_score"`
	ChangeScore   float64       `yaml:"change_score"`
	ChangeMoveATR float64       `yaml:"change_move_atr"`
	// ChangeRangeATR: zone changes are told only within this of price.
	ChangeRangeATR float64 `yaml:"change_range_atr"`
	// SlackEvents are the price events posted (zones scoring AlertMinScore
	// or more); the rest go to the alerts CSV only.
	SlackEvents []Event `yaml:"slack_events"`
	// LiveChanges posts the watcher's hourly zone changes too; otherwise
	// they go to the changes CSV and only the evening build's digest posts.
	LiveChanges bool `yaml:"live_changes"`
}

// Posts reports whether an event goes to Slack.
func (c Config) Posts(e Event) bool {
	for _, x := range c.SlackEvents {
		if x == e {
			return true
		}
	}
	return false
}

// Default is the starting configuration; configs/levels.yaml overrides it.
func Default() Config {
	return Config{
		Weights:     Weights{Touches: 25, Volume: 25, Swing: 20, Recent: 15, Confluence: 15},
		ATRPeriod:   14,
		RangeATR:    8,
		SwingATR:    map[TF]float64{TF15m: 3, TF1h: 2.5, TF4h: 2, TFD: 1.5, TFW: 1},
		TFWeight:    map[TF]float64{TF15m: 0.4, TF1h: 0.55, TF4h: 0.7, TFD: 0.85, TFW: 1},
		VPLookback:  map[TF]int{TF15m: 5, TF1h: 20, TF4h: 60, TFD: 250, TFW: 500},
		VPBinATR:    0.1,
		VPValueArea: 0.7,
		HVNMult:     1.5,
		PsychATR:    3,
		FibRatios:   []float64{0.382, 0.5, 0.618, 0.786},

		ClusterATR:  0.25,
		MinWidthATR: 0.1,
		MaxWidthATR: 0.6,

		ReactionATR:        0.5,
		TouchesCap:         8,
		RecentHalflifeDays: 20,
		StaleHalflifeDays:  90,
		StaleFloor:         0.25,
		UnprovenCap:        40,
		BrokenFactor:       0.5,

		ApproachATR:   0.5,
		NearATR:       0.2,
		RejectATR:     0.3,
		RearmATR:      1,
		Cooldown:      45 * time.Minute,
		ConfirmTF:     TF15m,
		AlertMinScore: 75,
		ChangeScore:   15,
		ChangeMoveATR: 0.25,

		ChangeRangeATR: 2,
		SlackEvents:    []Event{Rejection, Breakout, Breakdown},
	}
}

// Load reads a YAML file over the defaults: keys it leaves out keep them.
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.ATRPeriod < 2 || c.ClusterATR <= 0 || c.VPBinATR <= 0 || c.ReactionATR <= 0 {
		return c, fmt.Errorf("%s: atr_period, cluster_atr, vp_bin_atr and reaction_atr must be positive", path)
	}
	if c.ConfirmTF != TF15m && c.ConfirmTF != TF5m && c.ConfirmTF != TF1h {
		return c, fmt.Errorf("%s: confirm_tf must be 5m, 15m or 1h", path)
	}
	return c, nil
}
