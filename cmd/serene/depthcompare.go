package main

import (
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"serene/internal/cost"
	"serene/internal/market"
	"serene/internal/paper"
)

// depthVariants is OBI and OFI with no entry filter, each alone, and all.
func depthVariants() []paper.ImbConfig {
	var out []paper.ImbConfig
	for _, s := range []string{paper.OBI, paper.OFI} {
		for _, v := range []struct {
			name             string
			cvd, vwap, micro bool
		}{{"", false, false, false}, {"+cvd", true, false, false}, {"+vwap", false, true, false},
			{"+micro", false, false, true}, {"+all", true, true, true}} {
			c := paper.DefaultImb(s)
			c.Strategy, c.CVD, c.VWAP, c.Micro = s+v.name, v.cvd, v.vwap, v.micro
			out = append(out, c)
		}
	}
	return out
}

// compareDepth re-runs the recorded days under dir with every variant and
// prints each one's trades, win rate, profit and daily t, by feed.
func compareDepth(dir, what string, costs *cost.Schedule) error {
	var cfgs []paper.ImbConfig
	var setups []paper.SetupConfig
	var names []string
	switch what {
	case "filters":
		cfgs = depthVariants()
	case "setup":
		setups = setupVariants()
	case "near":
		setups = setupNear()
	default:
		return fmt.Errorf("--compare %q: filters, setup or near", what)
	}
	for _, c := range cfgs {
		names = append(names, c.Strategy)
	}
	for _, c := range setups {
		names = append(names, c.Name)
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var days []market.Date
	for _, e := range es {
		if d, err := market.ParseDate(e.Name()); err == nil && e.IsDir() && fileExists(depthLegsPath(dir, d)) {
			days = append(days, d)
		}
	}
	runs, errs := make([]*depthRun, len(days)), make([]error, len(days))
	gate := make(chan struct{}, 4) // a day's frames are some 300 MB
	var wg sync.WaitGroup
	for i, d := range days {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			var legs []depthLeg
			if _, errs[i] = readJSONFile(depthLegsPath(dir, d), &legs); errs[i] != nil {
				return
			}
			frames, err := recordedFrames(dir, d)
			if err != nil {
				errs[i] = err
				return
			}
			r := newDepthRunOf(d, legs, cfgs)
			r.addSetups(setups)
			replayFrames(r, frames)
			r.tick(d.At(15, 31))
			runs[i] = r
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	fmt.Printf("%d days\n%-18s %-7s %6s %5s %8s %8s %8s %7s %8s %8s %5s %7s %8s\n", len(days),
		"rules", "feed", "trades", "win%", "gross", "charges", "net", "a trade", "1st half", "2nd half", "t", "MDD", "ex best3")
	for _, name := range names {
		for _, f := range depthFeeds {
			var n, wins int
			var gross, charges, sum, sq float64
			var half [2]float64
			var cum, peak, mdd float64
			var byDay []float64
			for i, r := range runs {
				day := 0.0
				for _, t := range r.imbs[name+"/"+f].Trades {
					row, err := depthRow(t, r.legs, costs)
					if err != nil {
						return err
					}
					n++
					if row.Net() > 0 {
						wins++
					}
					gross += row.Gross().Rupees()
					charges += row.Charges.Rupees()
					day += row.Net().Rupees()
					cum += row.Net().Rupees()
					peak = max(peak, cum)
					mdd = max(mdd, peak-cum)
				}
				half[2*i/len(runs)] += day
				sum += day
				sq += day * day
				byDay = append(byDay, day)
			}
			k := float64(len(runs))
			t := sum / k / math.Sqrt((sq-sum*sum/k)/(k-1)/k)
			slices.Sort(byDay)
			rest := 0.0
			for _, v := range byDay[:max(0, len(byDay)-3)] {
				rest += v
			}
			fmt.Printf("%-18s %-7s %6d %5.0f %8.0f %8.0f %8.0f %7.0f %8.0f %8.0f %5.1f %7.0f %8.0f\n", name, f, n,
				100*float64(wins)/float64(max(n, 1)), gross, charges, sum, sum/float64(max(n, 1)), half[0], half[1], t, mdd, rest)
		}
	}
	for i, c := range setups {
		for _, f := range depthFeeds {
			seen := 0
			for _, r := range runs {
				seen += r.setups[f][i].Seen
			}
			fmt.Printf("%s %s: all five conditions came true %d times\n", c.Name, f, seen)
		}
	}
	return nil
}

// setupVariants is the combined setup with no confirmation, each kind, both,
// and each side alone.
func setupVariants() []paper.SetupConfig {
	var out []paper.SetupConfig
	for _, v := range []struct {
		name                        string
		buy, sell, breakout, retest bool
	}{{"five, no confirm", true, true, false, false}, {"five+breakout", true, true, true, false},
		{"five+retest", true, true, false, true}, {"five+either", true, true, true, true},
		{"either, buy only", true, false, true, true}, {"either, sell only", false, true, true, true}} {
		c := paper.DefaultSetup()
		c.Name, c.Buy, c.Sell, c.Breakout, c.Retest = v.name, v.buy, v.sell, v.breakout, v.retest
		out = append(out, c)
	}
	return out
}

// setupNear is the breakout setup with one number moved at a time: a real
// effect should survive that.
func setupNear() []paper.SetupConfig {
	var out []paper.SetupConfig
	for _, v := range []struct {
		name string
		set  func(*paper.SetupConfig)
	}{{"breakout", func(*paper.SetupConfig) {}},
		{"range 3m", func(c *paper.SetupConfig) { c.Range = 3 * time.Minute }},
		{"range 4m", func(c *paper.SetupConfig) { c.Range = 4 * time.Minute }},
		{"range 7m", func(c *paper.SetupConfig) { c.Range = 7 * time.Minute }},
		{"range 10m", func(c *paper.SetupConfig) { c.Range = 10 * time.Minute }},
		{"arm 1m", func(c *paper.SetupConfig) { c.Arm = time.Minute }},
		{"arm 4m", func(c *paper.SetupConfig) { c.Arm = 4 * time.Minute }},
		{"OBI rise 15s", func(c *paper.SetupConfig) { c.OBIRise = 15 * time.Second }},
		{"OBI rise 60s", func(c *paper.SetupConfig) { c.OBIRise = time.Minute }},
		{"VWAP hold 10s", func(c *paper.SetupConfig) { c.VWAPHold = 10 * time.Second }},
		{"VWAP hold 2m", func(c *paper.SetupConfig) { c.VWAPHold = 2 * time.Minute }}} {
		c := paper.DefaultSetup()
		c.Retest = false
		v.set(&c)
		c.Name = v.name
		out = append(out, c)
	}
	return out
}

// addSetups runs the setups beside r's books. Their time exits and trades go
// through r.imbs like any other's.
func (r *depthRun) addSetups(cfgs []paper.SetupConfig) {
	r.setups = map[string][]*paper.Setup{}
	for _, c := range cfgs {
		for _, f := range depthFeeds {
			s := paper.NewSetup(c, f)
			for _, l := range r.legs {
				key := l.Fyers
				if f == "upstox" {
					key = l.UpstoxKey
				}
				s.AddLeg(key, depthLegName(l), l.Right, l.Lot)
				s.SetFlow(key, r.flows[l.UpstoxKey])
			}
			r.setups[f] = append(r.setups[f], s)
			r.imbs[c.Name+"/"+f] = s.Imb
		}
	}
}
