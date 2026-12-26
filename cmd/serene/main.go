// Command serene researches and trades Indian index options.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"serene/internal/analytics"
	"serene/internal/auth"
	"serene/internal/bhav"
	"serene/internal/cost"
	"serene/internal/data"
	"serene/internal/ingest"
	"serene/internal/margin"
	"serene/internal/market"
	"serene/internal/nse"
	"serene/internal/regime"
	"serene/internal/risk"
	"serene/internal/sim"
	"serene/internal/slack"
	"serene/internal/strategy"
	"serene/internal/synth"
	"serene/internal/upstox"
	"serene/web"
)

const usage = `serene researches and trades Indian index options.

  serene auth [--no-open]          the login page on 127.0.0.1:8080: log in to each broker, see where each login went
  serene auth status               show each broker's login, never the token
  serene auth logout BROKER        revoke a token at the broker and delete it
  serene auth push [BROKER...]     hand stored logins to hearth again
  serene auth pull [BROKER...]     copy hearth's logins to this machine; a new Fyers login starts fyers watch

  serene manual [--addr 127.0.0.1:8767] [--slack] [--limit-wait 60s]   the manual trades page: REAL Nifty orders on Zerodha / Upstox

  serene research synth       --from DATE --to DATE [--underlying NIFTY] [--seed N] [--data DIR]
  serene research backtest    --config FILE [--unseal] [--holdout FILE]
  serene research sweep       --config FILE [--unseal] [--holdout FILE]
  serene research walkforward --config FILE [--unseal] [--holdout FILE]

  serene research fetch       [--underlying NIFTY] [--from DATE] [--to DATE] [--band-pct 5] [--data DIR]
  serene research coverage    [--underlying NIFTY] [--data DIR]
  serene research mcxcloud    [--names A,B] [--n 5] [--exit swing30|vote30|cloud30|ha30|2R] [--nine-k 1] [--table NAME] [--grid] [--trades FILE]
  serene research mcxema      [--name GOLDM] [--from DATE] [--to DATE] [--split DATE] [--slip-ticks 1]
  serene research mcxemagap   [--name GOLDM] [--from DATE] [--to DATE] [--split DATE]   (EMA crosses with a minimum gap)
  serene research mcxemaexit  [--frame 15] [--fast 13] [--slow 34] [--from DATE] [--to DATE]   (EMA cross exit rules)
  serene research mcxhma      [--name GOLDM] [--from DATE] [--to DATE] [--split DATE] [--slip-ticks 1]   (Hull MA crosses and turns)
  serene research mcxmetals   [--names COPPER,ZINCMINI,...] [--from DATE] [--to DATE] [--split DATE] [--slip-ticks 1]   (EMA + Hull crosses on base metals)
  serene research mcxma10     [--names GOLDM,SILVERM] [--frame 10m] [--to DATE] [--split DATE] [--slip-ticks 1]   (SMA/EMA/HMA fast×slow mixes)
  serene research mcxstruct   (goldm/silverm_hma_1h gated by Dow HH/HL, LH/LL structure; research only)
  serene research mcxhmafwd   [--to DATE] [--judge] [--replay]   (frozen GOLDM 1h HMA-21 turn, sessions from 2026-11-11)
  serene research mcxemafwd   [--to DATE] [--judge] [--replay]   (frozen GOLDM 15m 13/34, sessions from 2026-11-11)
  serene research silvermfwd  [--strategy silverm_ema_15m|silverm_hma_1h] [--to DATE] [--judge] [--replay]   (frozen GOLDM rules on SILVERM, sessions from 2026-11-12)
  serene research mcxdow      [--names A,B] [--from DATE] [--to DATE] [--frame 1h] [--lookback 720h] [--multiple 2.5] [--slip-ticks 1] [--trades FILE]
  serene research dayfeatures [--from DATE] [--to DATE] [--data DIR] [--market DIR] [--out reports/dayfeatures.csv]
  serene research screens     [--from 2022-01-01] [--split 2024-01-01] [--slip-bps 5] [--pick scan,dir,HH:MM,N,exit [--unseal]]   (short term breakouts + volume shockers by run time)
  serene research stockdiv    [--from 2005-01-01] [--to 2022-12-31] [--top 200] [--cost-pct 0.24] [--slip-bps 10] [--data DIR]

  serene market fetch         [--from DATE] [--to DATE] [--rebuild] [--data DIR] [--catalog FILE]
  serene market report        [--date DATE] [--data DIR] [--catalog FILE] [--reports DIR]
  serene market daily         [--slack] [--data DIR] [--catalog FILE] [--reports DIR]
  serene market check         [--data DIR] [--catalog FILE]
  serene market holidays     [--year 2027] [--exchange NSE|MCX|NYSE] [--seed]   (the Postgres table serene.market_holidays; --seed adds the years it lacks from the built-in lists)
  serene market roc           [--slack] [--date YYYY-MM-DD] [--store DIR] [--sheet-only]   (--slack: MSTRM India Google Sheet; Slack only when NIFTY's ROC is near its bottom)

  serene equities fetch       [--from DATE] [--to DATE] [--rebuild] [--data DIR]
  serene equities check       [--symbols A,B] [--from DATE] [--to DATE] [--data DIR]
  serene equities adjust      [--symbols A,B] [--recheck] [--data DIR]
  serene equities daily       [--data DIR]
  serene equities near52      [--date DATE] [--pct 0.95] [--min-volume 10000] [--slack] [--data DIR] [--sheet-only]   (--slack: leading sectors → MSTRM India sheet, failures to Slack)
  serene scan open            [--csv data/scans] [--min-turnover 10] [--top 25] [--slack] [--data DIR]   (09:31: open = low/high held 15 min on indices + F&O stocks, breakouts + volume shockers so far; Kite quotes)
  serene scan close           [--peak-pct 0.2] [--min-turnover 10] [--top 25] [--slack] [--data DIR]   (16:00: closed at the day's high, breakouts + volume shockers on the day)
  serene scan pull            [--dest ~/INSIGHTS/scans] [--slack]   (copy hearth's scan CSVs here; --slack tells SLACK_ALERT_CHANNEL once a session where the screens' and key levels' CSVs are; a local timer runs it weekdays 16:15)
  serene levels build         [--for DATE] [--symbols A,B] [--slack] [--prune] [--config configs/levels.yaml]   (key-level zones of F&O stocks + indices, scored 0–100 → data/levels/<day>-zones.csv; hearth 15:45)
  serene levels watch         [--slack] [--symbols A,B] [--replay DATE]   (long-running on hearth: Kite ticks against the zones, events to data/levels/<day>-alerts.csv; --slack posts failures only)
  serene levels show SYMBOL   [--min 60] [--fresh]   (a symbol's zones and their score components)
  serene levels pull          [--dest ~/INSIGHTS/levels]   (copy hearth's levels CSVs here; a local timer runs it weekdays 16:00)
  serene us scan open         [--min-turnover 50] [--min-price 5] [--top 25] [--slack]   (liquid US stocks + SPY/QQQ/IWM/DIA from Alpaca, ALPACA_KEY_ID/ALPACA_SECRET_KEY; hearth 10:02 ET → data/scans/<day>-us-open.csv)
  serene us scan close        [--peak-pct 0.2] [--min-turnover 50] [--slack]   (hearth 16:20 ET)
  serene us near52            [--date DATE] [--pct 0.95] [--min-turnover 50] [--slack] [--sheet-only]   (CSV → data/us/near52, --slack: leading sectors → MSTRM US sheet; hearth 16:30 ET)
  serene near52 pull          [--dest ~/INSIGHTS/near52]   (copy hearth's near52 CSVs here, india/ and us/; a local timer runs it weekdays 20:45)
  serene us levels build      [--top 250] [--symbols A,B] [--slack]   (zones of the most traded US stocks + index ETFs → data/levels/us-<day>-zones.csv; hearth 16:40 ET)
  serene us levels watch      [--slack] [--poll 5s]   (long-running on hearth: IEX prices against the zones, 09:20–16:05 ET)
  serene us levels show SYM   [--min 60] [--fresh]

  serene fyers probe          [--underlying A,B] [--config configs/fyers.yaml]   (what history Fyers really serves; saves probe.parquet)
  serene fyers lots           (NSE/BSE F&O bhavcopies -> each expiry's lot, strikes and unadjusted price; universe.csv of every F&O stock since 2018)
  serene fyers all            [--underlying A,B]   (everything: spot, then expired options and futures, indices then stocks; runs for days, waits out the daily cap and token expiry)
  serene fyers sync           [--underlying A,B]   (lots, India VIX, then the MCX metals (mcx in the config: expired futures/options, then listed), then all: every missing spot day and expired option/future, then live; a Fyers login in serene auth, or a new one from serene auth pull, starts it in the background, under fyers watch)
  serene fyers watch          [--every 5m]         (runs fyers sync to the end: restarts it on errors, keeps a status message updated in SLACK_ALERT_CHANNEL, else SLACK_CHANNEL, posts when done; waits out a sync already running)
  serene fyers mcxlive        [--names GOLD,ZINC] [--max-days 120]   (listed MCX futures, and options in the strike band, 1m with OI, into ~/INSIGHTS/fyers/mcx)
  serene fyers live           [--underlying A,B] [--max-days 120]   (unexpired options in the strike band and futures, 1m with OI, through the last session; default the indices)
  serene fyers vix                                 (India VIX daily and 1m from the last stored day through today into ~/INSIGHTS/vix; fyers sync runs it on start and after each login)
  serene fyers index          [--underlying A,B] [--from 2017-10-01]   (1m and daily spot bars into ~/INSIGHTS/fyers)
  serene fyers backfill       [--underlying A,B] [--from DATE] [--to DATE]   (expired options and futures, 1m with OI; resumable)
  serene fyers update         [--underlying A,B]   (daily: live lot sizes, new spot days, newly expired options)
  serene fyers lot            --underlying NAME --from DATE --size N   (record a lot size for expiries from DATE)

  serene mcx fetch            [--names A,B] [--daily=true] [--minute=true] [--lookback-days 500] [--data DIR]

  serene etf fetch            [--symbols A,B] [--dir ~/INSIGHTS/etf] [--data data/equities]   (every NSE ETF, daily and 1m; resumable)

  serene backup               [--dry-run] [--config configs/backup.yaml]   (mirror data/ and ~/INSIGHTS onto the Seagate drive; run at end of day)

  serene ticks pull           [--dest ~/INSIGHTS/ticks] [--dry-run]   (move hearth's tick files of expired contracts here, then delete them on hearth; a local timer runs it weekdays 16:00)
  serene ticks expired        [--stage DIR [--delete SHA256]]   (on hearth: list, pack or delete the tick files whose contracts have expired)

  serene telegram login       (log this machine in to Telegram as you: phone, code, password; kept in secrets/telegram.session)
  serene telegram chats       (the channels and groups the account is in, with their ids)
  serene telegram day         [--chat "We trade"] [DATE]   (save a day's posts and photos, default today, to ~/INSIGHTS/wetrade/<day>)
  serene telegram trades      [--sheet] [DATE]   (check that day's trades.json, read by hand from the photos, against the total on their screen; --sheet: write it to the We Trade sheet's Telegram tab)
  serene whatsapp login       (scan WhatsApp Web's QR code in a Chrome profile of its own)
  serene posts pull           [--force] [--slack]   (We trade, Traders Edge and Multi-Asset SD posts of the last NSE session, each once; the serene-posts-pull timer runs it at 15:45)
  serene whatsapp day         [--only traders-edge|multi-asset-sd] [DATE]   (save a day's posts and photos, default today, of The Trader's Edge group and the channel Multi-Asset Trading with SD, to ~/INSIGHTS/<source>/<day>)
  serene whatsapp all         [--only SOURCE] [--since DATE]   (the same for everything WhatsApp Web still shows, or from DATE)

  serene google login         [--folder ID]   (sign this machine in to Google as you, for new sheets only: it reaches the folder you select and files serene made)
  serene google sheet NAME    [--folder ID]   (make a Google Sheet in that Drive folder, shared with the service account; prints its link, also when it is already there)

  serene slack delete         --channel NAME [--yes]   (delete the app's own messages and thread replies in a channel; counts only without --yes)

Not built yet:
  serene forward signals      [--fetch] [--slack] [--strategies goldm_ema_15m,goldm_hma_1h,silverm_ema_15m,silverm_hma_1h]   (new forward-test entries/exits, no P&L)
  serene forward buttons-test [--strategy goldm_hma_1h] [--side buy] [--channel ID]   (post a test futures button; click them against serene manual --slack --slack-dry-run)
  serene paper ticks          [--dir data/ticks] [--paper data/paper]   (long-running: Kite full-mode ticks of the ATM and ±100 NIFTY, SENSEX and BANKNIFTY CE/PE, the NIFTY 50 index and NIFTY's nearest future, 09:14–15:31 on trading days, into data/ticks)
  serene paper depth          [--sheet ID] [--until 2027-01-31] [--replay D] [--compare filters|setup|near] [--probe 30s] [--upstox-mode full_d30|full]   (long-running: NIFTY ATM CE/PE depth from Fyers TBT (50 levels) and Upstox, 09:14–15:31 on trading days, recorded to data/depth; OBI, OFI and five-signal breakout paper trades per feed, each written to the Google Sheet as it opens and closes; nothing to Slack)
  serene paper edge           [--trades data/edge/trades.json] [--slip 0.10]   (the WhatsApp "Traders edge" option trades on paper, replayed from Kite 1m bars: out as soon as the stock, or the MCX future, hits the stop, or on expiry day at 15:00, MCX 23:00; every trade and leg goes to the Traders Edge Google Sheet)
  serene paper edge --posted  [--trades FILE]   (only the posters' own entries, exits and reasons, to the sheet's Their trades tab)
  serene paper sd             [--calls FILE] [--sheet ID]   (what came of each call of the WhatsApp channel Multi-Asset Trading with SD, from ~/INSIGHTS/multi-asset-sd/calls.json and Kite 1m bars, MCX from the Fyers store, to its Google Sheet; deploy/hearth/edge.sh runs it too)
  serene paper ironfly        [--slack] [--check] [--replay <day>/chain.csv]   (NIFTY ATM iron fly 09:22–15:00, 2 lots on paper: one book adjusts on a held opening-range break, one never does; one pass a minute, all to SLACK_IRONFLY_CHANNEL)
  serene paper legsell        [--slack] [--check] [--sync-sheet] [--sheet ID]   (NIFTY call and put nearest ₹100 at 09:30, each sold after a 3% fall, 30% stop, closed 09:25 the next trading day; first expiry after today; on paper, every leg in a Google Sheet)
  serene paper oflow          [--slack] [--check [--at "2026-12-22 09:20"]] [--sync-sheet] [--sheet ID]   (09:20: F&O stocks ranked by the order-flow terminal's Strongest Flow from Kite; the top 2 bearish each get a 1-lot put spread, nearest put less the next strike below, closed 15:15; on paper, every spread in a Google Sheet)
  serene paper expmom         [--slack] [--check [--probe 5s]] [--sync-sheet] [--sheet ID]   (long-running: on NIFTY and SENSEX expiry days, the first OTM option up 20% in 5 minutes, first two signals a day, 10% stop, 3% trail once 2.2% up; on paper from live ticks, every trade in a Google Sheet)
  serene live stbt            [--slack] [--check] [--only nifty|sensex] [--live] [--sheet ID]   (1DTE ATM straddles, STBT: NIFTY 13:00 W&T −5 / SENSEX 11:00 W&T −10, SL 40% trail 20/10, re-entry at cost; 1 lot each on paper, every straddle in a Google Sheet)
  serene live cloudmom        [--slack] [--check] [--names GOLDM,SILVERM] [--frames 1h,2h] [--live] [--sheet ID]   (CloudMomentum aggressive: 1h and 2h, long+short, 3/5 vote, swing break, 3×ATR stop; 1 lot each on paper, every trade in a Google Sheet)
  serene research cloudmom    [--data ~/INSIGHTS/fyers/mcx] [--from 2026-01-01] [--to DATE] [--slip-ticks 1]   (replay; matches backtest101's bt-futures run)
  serene live mcx             [--slack] [--check] [--strategies goldm_hmasma_10m,silverm_hmasma_10m] [--min-days 20] [--channel C0CH2BZU202]   (10m HMA34/SMA89 cross, one lot each on Zerodha NRML, from the next cross)
  serene prod paper, serene prod live
`

// config is the YAML run file.
type config struct {
	Strategy   string          `yaml:"strategy"`
	Underlying string          `yaml:"underlying"`
	From       string          `yaml:"from"`
	To         string          `yaml:"to"`
	Capital    float64         `yaml:"capital"`
	DataDir    string          `yaml:"data_dir"`
	Settlement string          `yaml:"settlement"` // NSE data directory, or last_bar
	CostsFile  string          `yaml:"costs_file"`
	ReportDir  string          `yaml:"report_dir"`
	Params     strategy.Params `yaml:"params"`
	Sim        struct {
		SlippageBps float64 `yaml:"slippage_bps"`
		MinTicks    int64   `yaml:"min_ticks"`
		MaxWaitMins int     `yaml:"max_wait_minutes"`
	} `yaml:"sim"`
	Margin struct {
		NakedPct float64 `yaml:"naked_pct"`
	} `yaml:"margin"`
	// Risk is optional: without it, runs check margin only.
	Risk *struct {
		MaxDailyLoss       float64 `yaml:"max_daily_loss"` // rupees
		MaxLotsPerLeg      int64   `yaml:"max_lots_per_leg"`
		MaxOpenLots        int64   `yaml:"max_open_lots"`
		MaxOrdersPerMinute int     `yaml:"max_orders_per_minute"`
		MaxQuoteAgeSeconds int     `yaml:"max_quote_age_seconds"`
		MaxLimitAwayPct    float64 `yaml:"max_limit_away_pct"`
	} `yaml:"risk"`
	Sweep struct {
		Metric string               `yaml:"metric"`
		Grid   map[string][]float64 `yaml:"grid"`
	} `yaml:"sweep"`
	WalkForward struct {
		TrainDays int `yaml:"train_days"`
		TestDays  int `yaml:"test_days"`
	} `yaml:"walkforward"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "serene:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 1 && usesHolidays[args[0]] && args[1] != "holidays" {
		applyHolidays(ctx)
	}
	if len(args) > 0 && args[0] == "auth" {
		return runAuth(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "feed" {
		return runFeed(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "manual" {
		return runManual(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "posts" {
		return runPosts(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "backup" {
		return runBackup(ctx, args[1:])
	}
	if len(args) > 1 && args[0] == "whatsapp" {
		return runWhatsApp(ctx, args[1], args[2:])
	}
	if len(args) > 1 && args[0] == "telegram" {
		return runTelegram(ctx, args[1], args[2:])
	}
	if len(args) > 1 && args[0] == "google" {
		return runGoogle(ctx, args[1], args[2:])
	}
	if len(args) < 2 {
		fmt.Print(usage)
		return errors.New("expected a mode and a command")
	}
	if args[0] == "us" {
		return runUS(ctx, args[1:])
	}
	cmd, rest := args[0]+" "+args[1], args[2:]
	switch cmd {
	case "research synth":
		return runSynth(ctx, rest)
	case "research backtest", "research sweep", "research walkforward":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		path := fs.String("config", "", "run config file")
		holdout := fs.String("holdout", "configs/holdout.yaml", "data held back from research")
		unseal := fs.Bool("unseal", false, "allow a run into held-back data; it is recorded")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *path == "" {
			return errors.New("--config is required")
		}
		return runResearch(ctx, args[1], *path, *holdout, *unseal)
	case "research fetch":
		return runFetch(ctx, rest)
	case "research coverage":
		return runCoverage(ctx, rest)
	case "scan open":
		return runScan(ctx, "open", rest)
	case "scan close":
		return runScan(ctx, "close", rest)
	case "scan pull":
		return runScanPull(ctx, rest)
	case "near52 pull":
		return runNear52Pull(ctx, rest)
	case "levels build", "levels watch", "levels show", "levels pull":
		return runLevels(ctx, args[1], rest)
	case "research screens":
		return runScreensResearch(ctx, rest)
	case "research stockdiv":
		return runStockDiv(ctx, rest)
	case "research cloudmom":
		return runResearchCloudMom(ctx, rest)
	case "research mcxcloud":
		return runMCXCloud(ctx, rest)
	case "research mcxema":
		return runMCXEMA(ctx, rest)
	case "research mcxhma":
		return runMCXHMA(ctx, rest)
	case "research mcxmetals":
		return runMCXMetals(ctx, rest)
	case "research mcxma10":
		return runMCXMA10(ctx, rest)
	case "research silvermfwd":
		return runSilvermForward(ctx, rest)
	case "forward buttons-test":
		return runFutButtonsTest(ctx, args[2:])
	case "research mcxstruct":
		return runMCXStruct(ctx, args[2:])
	case "research mcxhmafwd":
		return runMCXHMAForward(ctx, rest)
	case "research mcxemafwd":
		return runMCXEMAForward(ctx, rest)
	case "research mcxemagap":
		return runMCXEMAGap(ctx, rest)
	case "research mcxemaexit":
		return runMCXEMAExit(ctx, rest)
	case "research mcxdow":
		return runMCXDow(ctx, rest)
	case "research dayfeatures":
		return runDayFeatures(ctx, rest)
	case "market fetch":
		return runMarketFetch(ctx, rest)
	case "market report":
		return runMarketReport(ctx, rest)
	case "market daily":
		return runMarketDaily(ctx, rest)
	case "market check":
		return runMarketCheck(ctx, rest)
	case "market holidays":
		return runMarketHolidays(ctx, rest)
	case "market roc":
		return runMarketROC(ctx, rest)
	case "equities fetch":
		return runEquitiesFetch(ctx, rest)
	case "equities check":
		return runEquitiesCheck(ctx, rest)
	case "equities adjust":
		return runEquitiesAdjust(ctx, rest)
	case "equities daily":
		return runEquitiesDaily(ctx, rest)
	case "equities near52":
		return runEquitiesNear52(ctx, rest)
	case "mcx fetch":
		return runMCXFetch(ctx, rest)
	case "etf fetch":
		return runETFFetch(ctx, rest)
	case "fyers tick":
		return runFyersTick(ctx, rest)
	case "fyers mcxopt":
		return runFyersMCXOpt(ctx, rest)
	case "fyers mcx":
		return runFyersMCX(ctx, rest)
	case "fyers mcxlive":
		return runFyersMCXLive(ctx, rest)
	case "fyers watch":
		return runFyersWatch(ctx, rest)
	case "fyers probe", "fyers index", "fyers backfill", "fyers update", "fyers lot", "fyers lots", "fyers all", "fyers sync", "fyers live", "fyers vix":
		return runFyers(ctx, args[1], rest)
	case "forward signals":
		return runForwardSignals(ctx, rest)
	case "slack delete":
		return runSlackDelete(ctx, rest)
	case "paper ticks":
		return runTicks(ctx, rest)
	case "ticks expired":
		return runTicksExpired(ctx, rest)
	case "ticks pull":
		return runTicksPull(ctx, rest)
	case "paper depth":
		return runDepth(ctx, rest)
	case "paper edge":
		return runEdge(ctx, rest)
	case "paper sd":
		return runSDCalls(ctx, rest)
	case "paper ironfly":
		return runIronFly(ctx, rest)
	case "paper legsell":
		return runLegSell(ctx, rest)
	case "paper expmom":
		return runExpMom(ctx, rest)
	case "paper oflow":
		return runOFlow(ctx, rest)
	case "live stbt":
		return runLiveSTBT(ctx, rest)
	case "live cloudmom":
		return runLiveCloudMom(ctx, rest)
	case "live mcx":
		return runLiveMCX(ctx, rest)
	case "prod paper", "prod live":
		return fmt.Errorf("%q is not built yet", cmd)
	}
	fmt.Print(usage)
	return fmt.Errorf("unknown command %q", cmd)
}

func openTokens(ctx context.Context) (*auth.PGStore, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	sealer, err := auth.NewSealer(os.Getenv("SERENE_TOKEN_KEY"))
	if err != nil {
		return nil, err
	}
	return auth.OpenPostgres(ctx, os.Getenv("SERENE_DATABASE_URL"), sealer, "serene")
}

func runFetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	underlying := fs.String("underlying", "NIFTY", "underlying name")
	from := fs.String("from", "2000-01-01", "first expiry")
	to := fs.String("to", "2100-01-01", "last expiry")
	band := fs.Float64("band-pct", 5, "keep strikes this far outside the index's range in the month before expiry")
	dir := fs.String("data", "data/upstox", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	f, err := market.ParseDate(*from)
	if err != nil {
		return err
	}
	t, err := market.ParseDate(*to)
	if err != nil {
		return err
	}
	tokens, err := openTokens(ctx)
	if err != nil {
		return err
	}
	defer tokens.Close()
	token, err := auth.Load(ctx, tokens, "upstox")
	if err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	cfg := ingest.Config{Underlying: *underlying, Dir: *dir, BandPct: *band, From: f, To: t,
		Log: func(format string, a ...any) {
			fmt.Printf("%s "+format+"\n", append([]any{time.Now().In(market.IST).Format("15:04:05")}, a...)...)
		}}
	return ingest.Run(ctx, cfg, store, upstox.New(token.AccessToken))
}

func runCoverage(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("coverage", flag.ContinueOnError)
	underlying := fs.String("underlying", "NIFTY", "underlying name")
	dir := fs.String("data", "data/upstox", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	cov, err := ingest.Report(ctx, *dir, *underlying, store)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "expiry\ttype\tlot\tlisted\tselected\tempty\tthin\tbars\tdropped")
	var selected, empty, thin, bars, dropped int
	for _, e := range cov.Expiries {
		kind := "monthly"
		if e.Weekly {
			kind = "weekly"
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n", e.Expiry, kind, e.LotSize, e.Listed, e.Selected, e.Empty, e.Thin, e.Bars, e.Dropped)
		selected += e.Selected
		empty += e.Empty
		thin += e.Thin
		bars += e.Bars
		dropped += e.Dropped
	}
	w.Flush()
	fmt.Printf("\n%d expiries, %d contracts, %d bars. %d contracts empty, %d thin (under 100 bars), %d candles dropped outside session.\n",
		len(cov.Expiries), selected, bars, empty, thin, dropped)
	if len(cov.Days) > 0 {
		fmt.Printf("%d trading days stored, %s to %s.\n", len(cov.Days), cov.Days[0].Date, cov.Days[len(cov.Days)-1].Date)
	}
	fmt.Printf("Missing expiries: %s\n", listOrNone(cov.Gaps))
	fmt.Printf("Expiries with no bars: %s\n", listOrNone(cov.Empty))
	fmt.Printf("Days with options but no index: %s\n", listOrNone(cov.NoIndex))
	fmt.Printf("Days with a short index session: %s\n", listOrNone(cov.Short))
	return nil
}

// marketFirstDay is before the earliest published index file, so a backfill
// finds the true start for itself.
const marketFirstDay = "2012-01-01"

func marketLog(format string, a ...any) {
	fmt.Printf("%s "+format+"\n", append([]any{time.Now().In(market.IST).Format("15:04:05")}, a...)...)
}

func runMarketFetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market fetch", flag.ContinueOnError)
	from := fs.String("from", marketFirstDay, "first date")
	to := fs.String("to", "", "last date, default today")
	rebuild := fs.Bool("rebuild", false, "skip the download and rebuild the store from the raw files")
	dir := fs.String("data", "data/market", "data directory")
	catalog := fs.String("catalog", "configs/indices.yaml", "index catalog")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cat, err := nse.LoadCatalog(*catalog)
	if err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	var years []int
	if *rebuild {
		dates, err := nse.RawDates(*dir)
		if err != nil {
			return err
		}
		years = nse.Years(dates)
	} else {
		f, err := market.ParseDate(*from)
		if err != nil {
			return err
		}
		t := market.DateOf(time.Now())
		if *to != "" {
			if t, err = market.ParseDate(*to); err != nil {
				return err
			}
		}
		res, err := nse.Download(ctx, nse.Config{Dir: *dir, From: f, To: t, Log: marketLog}, nse.New())
		if err != nil {
			return err
		}
		years = nse.Years(append(res.New, res.Changed...))
	}
	unknown, err := nse.Rebuild(ctx, *dir, cat, store, years)
	if err != nil {
		return err
	}
	fmt.Printf("stored %d years. Names not in the catalog: %s\n", len(years), listOrNone(unknown))
	return nil
}

// runEquitiesFetch downloads NSE's daily cash market bhavcopy and rebuilds
// the years it touched. The default range is NSE's whole history.
func runEquitiesFetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("equities fetch", flag.ContinueOnError)
	from := fs.String("from", bhav.FirstDay.String(), "first date")
	to := fs.String("to", "", "last date, default today")
	rebuild := fs.Bool("rebuild", false, "skip the download and rebuild the store from the raw files")
	dir := fs.String("data", "data/equities", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	var years []int
	if *rebuild {
		dates, err := bhav.RawDates(*dir)
		if err != nil {
			return err
		}
		years = bhav.Years(dates)
	} else {
		f, err := market.ParseDate(*from)
		if err != nil {
			return err
		}
		t := market.DateOf(time.Now())
		if *to != "" {
			if t, err = market.ParseDate(*to); err != nil {
				return err
			}
		}
		if years, err = equitiesDownload(ctx, *dir, f, t); err != nil {
			return err
		}
	}
	if err := bhav.Rebuild(ctx, *dir, store, years); err != nil {
		return err
	}
	fmt.Printf("stored %d years in %s\n", len(years), filepath.Join(*dir, "stocks"))
	return nil
}

// runEquitiesCheck compares stored bhavcopy rows with Upstox daily candles for
// some EQ-series symbols. Bhavcopy prices are as traded, so a split or bonus
// shows as a run of mismatches before it if Upstox adjusts for it.
func runEquitiesCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("equities check", flag.ContinueOnError)
	symbols := fs.String("symbols", "RELIANCE,HDFCBANK,INFY,TCS,SBIN,ITC,TATASTEEL,IRCTC,SUZLON,YESBANK,ZEEL,20MICRONS",
		"comma-separated EQ-series symbols")
	from := fs.String("from", market.DateOf(time.Now()).AddDays(-365).String(), "first date")
	to := fs.String("to", market.DateOf(time.Now()).String(), "last date")
	dir := fs.String("data", "data/equities", "data directory")
	show := fs.Int("show", 5, "mismatches to print per symbol")
	adjusted := fs.Bool("adjusted", false, "apply the stored adjustment factors first, and allow 0.5% for rounding")
	if err := fs.Parse(args); err != nil {
		return err
	}
	f, err := market.ParseDate(*from)
	if err != nil {
		return err
	}
	t, err := market.ParseDate(*to)
	if err != nil {
		return err
	}
	tokens, err := openTokens(ctx)
	if err != nil {
		return err
	}
	defer tokens.Close()
	token, err := auth.Load(ctx, tokens, "upstox")
	if err != nil {
		return err
	}
	up := upstox.New(token.AccessToken)
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "symbol\tdays\tmatch\tohlc off\tvolume off\tonly bhav\tonly upstox")
	var notes []string
	for _, sym := range strings.Split(*symbols, ",") {
		rows, err := store.EquityDays(ctx, sym, "EQ", f, t)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Fprintf(tw, "%s\tno bhavcopy rows\n", sym)
			continue
		}
		// Files before 2011 carry no ISIN, so take the newest one.
		all, err := store.EquityDays(ctx, sym, "EQ", bhav.FirstDay, market.DateOf(time.Now()))
		if err != nil {
			return err
		}
		isin := all[len(all)-1].ISIN
		var candles []upstox.Candle
		// A decade per request is Upstox's limit for daily candles.
		for lo := f; !t.Before(lo); lo = lo.AddDays(3650) {
			hi := lo.AddDays(3649)
			if t.Before(hi) {
				hi = t
			}
			c, err := up.DailyCandles(ctx, "NSE_EQ|"+isin, lo, hi)
			if err != nil {
				return fmt.Errorf("%s: %w", sym, err)
			}
			candles = append(candles, c...)
		}
		factors, err := store.EquityFactors(ctx, sym)
		if err != nil {
			return err
		}
		factorOn := func(d market.Date) float64 {
			for _, f := range factors {
				if !d.Before(f.From) && !f.To.Before(d) {
					return f.FactorAll
				}
			}
			return 1
		}
		byDate := map[market.Date]upstox.Candle{}
		for _, c := range candles {
			byDate[market.DateOf(c.Time)] = c
		}
		var match, ohlcOff, volOff, onlyBhav, shown int
		for _, r := range rows {
			c, ok := byDate[r.Date]
			if !ok {
				onlyBhav++
				continue
			}
			delete(byDate, r.Date)
			o, h, l, cl := market.Rupees(c.Open), market.Rupees(c.High), market.Rupees(c.Low), market.Rupees(c.Close)
			priceOK := o == r.Open && h == r.High && l == r.Low && cl == r.Close
			volOK := c.Volume == r.Volume
			if *adjusted {
				f := factorOn(r.Date)
				near := func(u, b market.Paise) bool {
					return math.Abs(float64(u)-float64(b)*f) <= 0.005*float64(b)*f+1
				}
				r.Open, r.High, r.Low, r.Close = market.Rupees(r.Open.Rupees()*f), market.Rupees(r.High.Rupees()*f),
					market.Rupees(r.Low.Rupees()*f), market.Rupees(r.Close.Rupees()*f)
				f = 1
				priceOK = near(o, r.Open) && near(h, r.High) && near(l, r.Low) && near(cl, r.Close)
				volOK = true
			}
			switch {
			case priceOK && volOK:
				match++
				continue
			case !priceOK:
				ohlcOff++
			default:
				volOff++
			}
			if shown < *show {
				shown++
				notes = append(notes, fmt.Sprintf("%s %s  bhav %s/%s/%s/%s v%d  upstox %s/%s/%s/%s v%d", sym, r.Date,
					r.Open, r.High, r.Low, r.Close, r.Volume, o, h, l, cl, c.Volume))
			}
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\n", sym, len(rows), match, ohlcOff, volOff, onlyBhav, len(byDate))
	}
	tw.Flush()
	for _, n := range notes {
		fmt.Println(n)
	}
	return nil
}

func marketMeta(cat *nse.Catalog) func(string) regime.Meta {
	return func(name string) regime.Meta {
		if e, ok := cat.Lookup(name); ok {
			return regime.Meta{Group: e.Group, Breadth: e.Breadth}
		}
		return regime.Meta{}
	}
}

func loadIndexRows(ctx context.Context, store *data.Store) ([]market.IndexDay, error) {
	return store.IndexDays(ctx, market.Date{Year: 2000, Month: 1, Day: 1}, market.DateOf(time.Now()))
}

func marketSnapshot(ctx context.Context, store *data.Store, cat *nse.Catalog, asOf, lastSent market.Date) (*regime.Snapshot, error) {
	rows, err := loadIndexRows(ctx, store)
	if err != nil {
		return nil, err
	}
	p := regime.NewPanel(rows, marketMeta(cat))
	return regime.Build(p, asOf, lastSent, nse.GroupSectoral, nse.GroupBroad)
}

func marketReportPath(dir string, d market.Date) string {
	return filepath.Join(dir, "market", d.String()+".html")
}

func runMarketReport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market report", flag.ContinueOnError)
	date := fs.String("date", "", "report date, default the latest close")
	dir := fs.String("data", "data/market", "data directory")
	catalog := fs.String("catalog", "configs/indices.yaml", "index catalog")
	reports := fs.String("reports", "reports", "report directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cat, err := nse.LoadCatalog(*catalog)
	if err != nil {
		return err
	}
	asOf := market.DateOf(time.Now())
	if *date != "" {
		if asOf, err = market.ParseDate(*date); err != nil {
			return err
		}
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	s, err := marketSnapshot(ctx, store, cat, asOf, asOf)
	if err != nil {
		return err
	}
	path := marketReportPath(*reports, s.Date)
	if err := regime.WriteReport(path, s); err != nil {
		return err
	}
	fmt.Println(strings.ReplaceAll(s.Summary(), "*", ""))
	fmt.Println("report:", path)
	card, err := renderCard(ctx, path, s)
	if err != nil {
		return err
	}
	fmt.Println("card:", card)
	return nil
}

// slackDM is a Slack client aimed at one conversation.
type slackDM struct {
	client  *slack.Client
	channel string
}

func openSlack(ctx context.Context) (*slackDM, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	token, target := os.Getenv("SLACK_TOKEN"), os.Getenv("SLACK_CHANNEL")
	if token == "" || target == "" {
		return nil, errors.New("--slack needs SLACK_TOKEN and SLACK_CHANNEL in .env")
	}
	c := slack.New(token)
	channel, err := c.Resolve(ctx, target)
	if err != nil {
		return nil, err
	}
	return &slackDM{c, channel}, nil
}

func runMarketDaily(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market daily", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "send the report to Slack, once per close")
	dir := fs.String("data", "data/market", "data directory")
	catalog := fs.String("catalog", "configs/indices.yaml", "index catalog")
	reports := fs.String("reports", "reports", "report directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var dm *slackDM
	if *useSlack {
		var err error
		if dm, err = openSlack(ctx); err != nil {
			return err
		}
	}
	err := marketDaily(ctx, *dir, *catalog, *reports, dm)
	if err != nil && dm != nil {
		// A broken job must not look like a quiet day.
		postAlert(ctx, dm.client, dm.channel, fmt.Sprintf(":x: *serene market daily failed:* %v", err))
	}
	return err
}

func marketDaily(ctx context.Context, dir, catalog, reports string, dm *slackDM) error {
	cat, err := nse.LoadCatalog(catalog)
	if err != nil {
		return err
	}
	store, err := data.Open(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	first, err := market.ParseDate(marketFirstDay)
	if err != nil {
		return err
	}
	today := market.DateOf(time.Now())
	res, err := nse.Download(ctx, nse.Config{Dir: dir, From: first, To: today, Log: marketLog}, nse.New())
	if err != nil {
		return err
	}
	unknown, err := nse.Rebuild(ctx, dir, cat, store, nse.Years(append(res.New, res.Changed...)))
	if err != nil {
		return err
	}
	dates, err := nse.RawDates(dir)
	if err != nil {
		return err
	}
	if len(dates) == 0 {
		return errors.New("no index files stored: run serene market fetch")
	}
	latest := dates[len(dates)-1]
	sent, err := nse.LoadSent(dir)
	if err != nil {
		return err
	}
	if expected := nse.ExpectedDate(today); latest.Before(expected) && sent.Noted != expected.String() {
		text := fmt.Sprintf("No NSE index file for %s: a holiday, or the source is down. Latest close stored is %s.", expected, latest)
		fmt.Println(text)
		if dm != nil {
			if err := dm.client.Post(ctx, dm.channel, text); err != nil {
				return err
			}
			sent.Noted = expected.String()
			if err := nse.SaveSent(dir, sent); err != nil {
				return err
			}
		}
	}
	switch step := sent.Next(latest); {
	case step == nse.Done, step == nse.AttachOnly && dm == nil:
		fmt.Println("already reported", latest)
		return nil
	case step == nse.AttachOnly:
		return attachReport(ctx, dm, dir, &sent, marketReportPath(reports, latest), latest)
	}
	lastSent := latest
	if sent.Reported != "" {
		if lastSent, err = market.ParseDate(sent.Reported); err != nil {
			return err
		}
	}
	s, err := marketSnapshot(ctx, store, cat, today, lastSent)
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		s.Warnings = append(s.Warnings, "New index names, not in the catalog: "+strings.Join(unknown, ", "))
	}
	for _, d := range res.Changed {
		s.Warnings = append(s.Warnings, fmt.Sprintf("NSE rewrote the file for %s, so the store was updated.", d))
	}
	path := marketReportPath(reports, s.Date)
	if err := regime.WriteReport(path, s); err != nil {
		return err
	}
	fmt.Println(strings.ReplaceAll(s.Summary(), "*", ""))
	fmt.Println("report:", path)
	card, cardErr := renderCard(ctx, path, s)
	if cardErr != nil {
		fmt.Fprintln(os.Stderr, "serene:", cardErr)
	} else {
		fmt.Println("card:", card)
	}
	if dm == nil {
		return nil
	}
	if cardErr == nil {
		err := dm.client.Upload(ctx, dm.channel, s.Brief(), reportFiles(path, s))
		if err == nil {
			sent.Reported, sent.Attached = s.Date.String(), s.Date.String()
			return nse.SaveSent(dir, sent)
		}
		cardErr = err
	}
	// The market summary still goes out as text, and the alert says why.
	if err := dm.client.Post(ctx, dm.channel, s.Summary()); err != nil {
		return err
	}
	sent.Reported = s.Date.String()
	if err := nse.SaveSent(dir, sent); err != nil {
		return err
	}
	return fmt.Errorf("summary sent as text, because the card failed: %w", cardErr)
}

func cardPath(reportPath string) string { return strings.TrimSuffix(reportPath, ".html") + ".png" }

// renderCard makes the image for Slack beside the report, using a scratch page.
func renderCard(ctx context.Context, reportPath string, s *regime.Snapshot) (string, error) {
	page := strings.TrimSuffix(reportPath, ".html") + ".card.html"
	defer os.Remove(page)
	if err := regime.WriteCard(page, s); err != nil {
		return "", err
	}
	out := cardPath(reportPath)
	return out, regime.RenderPNG(ctx, page, out, regime.CardHeight(s))
}

// reportFiles lists what goes to Slack. The summary doubles as the image's alt
// text, so everything in the picture also exists as words.
func reportFiles(path string, s *regime.Snapshot) []slack.File {
	return []slack.File{
		{Path: cardPath(path), Title: "Market card " + s.Date.String(), Alt: strings.ReplaceAll(s.Summary(), "*", "")},
		{Path: path, Title: "Full report " + s.Date.String()},
	}
}

func attachReport(ctx context.Context, dm *slackDM, dir string, sent *nse.Sent, path string, d market.Date) error {
	files := []slack.File{{Path: path, Title: "Full report " + d.String()}}
	if _, err := os.Stat(cardPath(path)); err == nil {
		files = append([]slack.File{{Path: cardPath(path), Title: "Market card " + d.String(), Alt: "Market card for " + d.String()}}, files...)
	}
	if err := dm.client.Upload(ctx, dm.channel, "Report for "+d.String(), files); err != nil {
		return fmt.Errorf("summary sent, but the report file failed: %w", err)
	}
	sent.Attached = d.String()
	return nse.SaveSent(dir, *sent)
}

// marketWindows are the falls that the regime review measures.
var marketWindows = []struct{ name, from, to string }{
	{"2015-16 fall", "2015-01-01", "2016-06-30"},
	{"2018-19 small-cap slide", "2018-01-01", "2019-12-31"},
	{"March 2020", "2020-01-01", "2020-06-30"},
	{"2021-22 fall", "2021-10-01", "2022-09-30"},
	{"2024-25 fall", "2024-09-01", "2025-06-30"},
}

func sortedNames(p *regime.Panel) []string {
	out := make([]string, 0, len(p.Series))
	for n := range p.Series {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func dateOrDash(d market.Date) string {
	if d.IsZero() {
		return "-"
	}
	return d.String()
}

func runMarketCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market check", flag.ContinueOnError)
	dir := fs.String("data", "data/market", "data directory")
	catalog := fs.String("catalog", "configs/indices.yaml", "index catalog")
	options := fs.String("options-data", "data/upstox", "options data, whose NIFTY days are compared with the index calendar")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cat, err := nse.LoadCatalog(*catalog)
	if err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	rows, err := loadIndexRows(ctx, store)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errors.New("no index data: run serene market fetch")
	}
	p := regime.NewPanel(rows, marketMeta(cat))
	first, last := p.Dates[0], p.Dates[len(p.Dates)-1]
	fmt.Printf("%d rows, %d indices, %d trading days, %s to %s\n\n", len(rows), len(p.Series), len(p.Dates), first, last)

	// Continuity proves the aliases: a wrong one shows up as a level jump.
	// Dividend Points is a running tally and VIX publishes a different previous
	// close, so their jumps are expected.
	type tally struct {
		name        string
		count, gaps int
		worst       float64
		worstDate   market.Date
		from, to    string
	}
	byName := map[string]*tally{}
	var names []string
	total, atRename := 0, 0
	for _, b := range nse.Continuity(rows, p.Dates, 0.05) {
		if cat.Group(b.Name) == "" || strings.Contains(b.Name, "Dividend Points") || b.Name == regime.VIX {
			continue
		}
		t, ok := byName[b.Name]
		if !ok {
			t = &tally{name: b.Name}
			byName[b.Name] = t
			names = append(names, b.Name)
		}
		if b.Gap {
			t.gaps++
			continue
		}
		t.count++
		total++
		if !strings.EqualFold(b.From, b.To) {
			atRename++
			fmt.Printf("  rename break: %s %s stored %s published %s, %s -> %s\n", b.Date, b.Name, b.Stored, b.Said, b.From, b.To)
		}
		if pct := math.Abs(float64(b.Said-b.Stored)) / float64(b.Stored) * 100; pct > t.worst {
			t.worst, t.worstDate, t.from, t.to = pct, b.Date, b.From, b.To
		}
	}
	sort.Slice(names, func(i, j int) bool { return byName[names[i]].worst > byName[names[j]].worst })
	fmt.Printf("Continuity breaks on consecutive days: %d, in %d indices. On a rename: %d\n", total, len(names), atRename)
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "index\tgroup\tbreaks\tacross gaps\tworst\ton\tnames that day")
	for i, n := range names {
		if i == 40 {
			fmt.Fprintf(w, "... %d more\n", len(names)-i)
			break
		}
		t := byName[n]
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%.2f%%\t%s\t%s -> %s\n", n, cat.Group(n), t.count, t.gaps, t.worst, dateOrDash(t.worstDate), t.from, t.to)
	}
	w.Flush()

	fmt.Println("\nRebases, adjusted out of history:")
	reb := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	for _, n := range sortedNames(p) {
		for _, r := range p.Series[n].Rebases {
			fmt.Fprintf(reb, "%s\t%s\t×%.3f\n", r.Date, n, r.Ratio)
		}
	}
	reb.Flush()

	if o, err := data.Open(*options); err == nil {
		defer o.Close()
		days, err := o.Days("NIFTY", first, last)
		if err != nil {
			return err
		}
		stored := map[market.Date]bool{}
		for _, d := range p.Dates {
			stored[d] = true
		}
		onOptions := map[market.Date]bool{}
		var noIndex, noOptions []string
		for _, d := range days {
			onOptions[d] = true
			if !stored[d] {
				noIndex = append(noIndex, d.String())
			}
		}
		if len(days) > 0 {
			for _, d := range p.Dates {
				if !d.Before(days[0]) && !onOptions[d] {
					noOptions = append(noOptions, d.String())
				}
			}
		}
		fmt.Printf("\nCalendar against %d NIFTY days. Missing from index files: %s\n", len(days), listOrNone(noIndex))
		fmt.Printf("Index files with no NIFTY day: %s\n", listOrNone(noOptions))
	}

	days := regime.Timeline(p)
	if len(days) == 0 {
		return fmt.Errorf("no history for %s", regime.Market)
	}
	fmt.Printf("\nRegime changes, %s to %s\n", days[0].Date, days[len(days)-1].Date)
	w = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "date\tchange\tNifty 500\tdrawdown\tdays in previous")
	changes := regime.Transitions(days)
	for _, t := range changes {
		fmt.Fprintf(w, "%s\t%s to %s\t%.0f\t%.1f%%\t%d\n", t.Date, t.From, t.To, t.Close, t.Drawdown, t.Days)
	}
	w.Flush()

	windows := make([]regime.Window, 0, len(marketWindows))
	for _, m := range marketWindows {
		from, err := market.ParseDate(m.from)
		if err != nil {
			return err
		}
		to, err := market.ParseDate(m.to)
		if err != nil {
			return err
		}
		windows = append(windows, regime.Window{Name: m.name, From: from, To: to})
	}
	fmt.Println("\nKnown falls")
	w = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "episode\tpeak\ttrough\tfall\tleft Bull\tat\tentered Bear\tat\tback to Bull\tabove trough")
	for _, e := range regime.Review(days, windows) {
		fmt.Fprintf(w, "%s\t%s\t%s\t%.1f%%\t%s\t%.1f%%\t%s\t%.1f%%\t%s\t%.1f%%\n", e.Name, dateOrDash(e.Peak), dateOrDash(e.Trough), e.Fall,
			dateOrDash(e.LeftBull), e.LeftBullDD, dateOrDash(e.EnteredBear), e.BearDD, dateOrDash(e.Bull), e.BullGain)
	}
	w.Flush()

	bearOutside := 0
	for _, t := range changes {
		if t.To != regime.Bear {
			continue
		}
		inside := false
		for _, win := range windows {
			inside = inside || (!t.Date.Before(win.From) && !win.To.Before(t.Date))
		}
		if !inside {
			bearOutside++
		}
	}
	fmt.Printf("\nBear calls outside those falls: %d\n", bearOutside)

	const forward = 63
	fmt.Printf("\nWhat followed each state over %d trading days. In-sample and overlapping, so this describes history and proves no edge.\n", forward)
	w = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "state\tdays\tshare\tmean return\tpositive\tworst")
	for _, s := range regime.Stats(days, forward) {
		fmt.Fprintf(w, "%s\t%d\t%.0f%%\t%+.1f%%\t%.0f%%\t%+.1f%%\n", s.State, s.Days, s.Share, s.Forward, s.Positive, s.WorstNext)
	}
	return w.Flush()
}

func listOrNone(v []string) string {
	if len(v) == 0 {
		return "none"
	}
	return fmt.Sprintf("%d: %s", len(v), strings.Join(v, ", "))
}

func runAuth(ctx context.Context, args []string) error {
	store, err := openTokens(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "local address; must match the redirect URLs registered with each broker")
	_, hearthErr := os.Stat(hearthEnv)
	noOpen := fs.Bool("no-open", false, "don't open the page in the browser")
	force := fs.Bool("force", false, "auto: log in again even when the stored login lasts the day")
	show := fs.Bool("show", false, "auto: show Chrome's window instead of running it headless")
	useSlack := fs.Bool("slack", false, "auto: post failures to SLACK_ALERT_CHANNEL")
	toHearth := fs.Bool("hearth", hearthErr == nil, "also store Zerodha and Upstox logins on hearth (needs "+hearthEnv+" and the iac AWS profile)")
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	// Flags may come after the broker names too: serene auth push zerodha --hearth=false
	var flags, names []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			names = append(names, a)
		}
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("give flags as --name=value: %v", fs.Args())
	}
	base := "http://" + *addr
	providers := auth.ProvidersFromEnv(base)
	srv := &auth.Server{Addr: *addr, Providers: providers, Store: store}

	switch sub {
	case "auto": // on hearth, from the serene-autologin timer
		return authAuto(ctx, store, providers, names, *force, *show, *useSlack)
	case "put": // on hearth, from serene auth's push
		return authPut(ctx, store, names)
	case "pull":
		return authPull(ctx, store, names)
	case "push":
		if len(names) == 0 {
			names = []string{"zerodha", "upstox", "breeze", "fyers"}
		}
		var errs []error
		for _, name := range names {
			if err := afterLogin(ctx, store, name, *toHearth, printDelivery(name)); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			}
		}
		return errors.Join(errs...)
	case "status":
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "broker\tstate\tuser\texpires")
		for _, s := range srv.Statuses(ctx) {
			expires := "-"
			if s.ExpiresAt != nil {
				expires = s.ExpiresAt.In(market.IST).Format("Mon 2 Jan 15:04 IST")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.Name, s.State, s.UserID, expires)
		}
		return w.Flush()
	case "logout":
		if len(names) != 1 {
			return errors.New("usage: serene auth logout BROKER")
		}
		name := names[0]
		known := false
		for _, b := range auth.Brokers {
			known = known || b.Name == name
		}
		if !known {
			return fmt.Errorf("unknown broker %q", name)
		}
		if err := auth.Logout(ctx, store, providers[name], name, time.Now()); err != nil {
			return err
		}
		fmt.Printf("logged out of %s\n", name)
		return nil
	case "", "login":
	default:
		return fmt.Errorf("unknown auth command %q", sub)
	}

	if len(names) > 0 {
		return errors.New("log in on the page: serene auth opens it (serene auth push BROKER resends a login)")
	}
	if tls, err := store.TLS(ctx); err == nil && !tls {
		fmt.Fprintln(os.Stderr, "warning: the database connection isn't using TLS. Tokens are encrypted anyway, but other data is not.")
	}
	if len(providers) == 0 {
		return errors.New("no broker keys found in .env")
	}
	if u, ok := providers["upstox"].(*auth.Upstox); ok {
		fmt.Println("Upstox redirect URI (must exactly match your app):", u.RedirectURI)
	}
	srv.UI = web.Dist()
	srv.After = func(ctx context.Context, broker string, report func(auth.Delivery)) {
		if err := afterLogin(ctx, store, broker, *toHearth, func(d auth.Delivery) {
			report(d)
			printDelivery(broker)(d)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", broker, err)
		}
	}
	srv.Log = func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	fmt.Printf("Logins on %s (Ctrl+C to stop)\n", base)
	if !*noOpen {
		openBrowser(base)
	}
	err = srv.Run(ctx)
	srv.Settle()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// terminalLogin logs in to each broker in turn: it prints the broker's login
// URL and opens it, then takes the token pasted here (or the whole redirected
// URL), or finishes by itself when the broker redirects to this machine.
// openBrowser is best effort, because the URL has already been printed.
func openBrowser(url string) {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	if cmd := exec.Command(name, url); cmd.Start() == nil {
		go cmd.Wait()
	}
}

func runSynth(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("synth", flag.ContinueOnError)
	from := fs.String("from", "", "first date")
	to := fs.String("to", "", "last date")
	dir := fs.String("data", "data/synthetic", "data directory")
	seed := fs.Uint64("seed", 1, "random seed")
	underlying := fs.String("underlying", "NIFTY", "underlying name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	f, err := market.ParseDate(*from)
	if err != nil {
		return err
	}
	t, err := market.ParseDate(*to)
	if err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	cfg := synth.Default(f, t, *seed)
	cfg.Underlying = *underlying
	days, err := synth.Generate(ctx, store, cfg)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %d synthetic trading days to %s\n", days, *dir)
	return nil
}

func loadConfig(path string) (config, analytics.Spec, error) {
	var c config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, analytics.Spec{}, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true) // a misspelt setting must not fall back to a default
	if err := dec.Decode(&c); err != nil {
		return c, analytics.Spec{}, fmt.Errorf("parse %s: %w", path, err)
	}
	from, err := market.ParseDate(c.From)
	if err != nil {
		return c, analytics.Spec{}, err
	}
	to, err := market.ParseDate(c.To)
	if err != nil {
		return c, analytics.Spec{}, err
	}
	costs, err := cost.Load(c.CostsFile)
	if err != nil {
		return c, analytics.Spec{}, err
	}
	simCfg := sim.DefaultConfig()
	simCfg.SlippageBps = c.Sim.SlippageBps
	simCfg.MinTicks = c.Sim.MinTicks
	if c.Sim.MaxWaitMins > 0 {
		simCfg.MaxWait = time.Duration(c.Sim.MaxWaitMins) * time.Minute
	}
	if c.Margin.NakedPct <= 0 {
		return c, analytics.Spec{}, errors.New("margin.naked_pct must be positive")
	}
	if c.Capital <= 0 {
		return c, analytics.Spec{}, errors.New("capital must be positive")
	}
	spec := analytics.Spec{Strategy: c.Strategy, Underlying: c.Underlying, Params: c.Params,
		From: from, To: to, Capital: market.Rupees(c.Capital), Sim: simCfg,
		Margin: margin.Model{NakedPct: c.Margin.NakedPct}, Costs: costs}
	if r := c.Risk; r != nil {
		spec.Risk = &risk.Limits{MaxDailyLoss: market.Rupees(r.MaxDailyLoss), MaxLotsPerLeg: r.MaxLotsPerLeg,
			MaxOpenLots: r.MaxOpenLots, MaxOrdersPerMinute: r.MaxOrdersPerMinute,
			MaxQuoteAge: time.Duration(r.MaxQuoteAgeSeconds) * time.Second, MaxLimitAwayPct: r.MaxLimitAwayPct}
		if _, err := risk.New(*spec.Risk); err != nil {
			return c, analytics.Spec{}, err
		}
	}
	return c, spec, nil
}

// settlementIndex names the NSE index each underlying settles against.
var settlementIndex = map[string]string{"NIFTY": "Nifty 50", "BANKNIFTY": "Nifty Bank"}

// settlementCloses loads the official closes expiries settle at. The setting is
// required, so a real-data run can't settle at the last bar by omission.
func settlementCloses(ctx context.Context, c config, spec analytics.Spec) (map[market.Date]market.Paise, error) {
	switch c.Settlement {
	case "":
		return nil, errors.New("settlement is required: the NSE data directory, or last_bar for synthetic data")
	case "last_bar":
		return nil, nil
	}
	store, err := data.Open(c.Settlement)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	// A Fyers store holds each index's own daily closes, which is the only
	// settlement source for BSE indices such as SENSEX.
	if _, err := os.Stat(filepath.Join(c.Settlement, "daily", "underlying="+spec.Underlying+".parquet")); err == nil {
		bars, err := store.Daily(ctx, spec.Underlying)
		if err != nil {
			return nil, err
		}
		closes := map[market.Date]market.Paise{}
		for _, b := range bars {
			if d := market.DateOf(b.Time); !d.Before(spec.From) && !spec.To.Before(d) {
				closes[d] = b.Close
			}
		}
		return closes, nil
	}
	name, ok := settlementIndex[spec.Underlying]
	if !ok {
		return nil, fmt.Errorf("no settlement index for %s: set settlement to a Fyers store, e.g. ~/INSIGHTS/fyers", spec.Underlying)
	}
	rows, err := store.IndexDays(ctx, spec.From, spec.To)
	if err != nil {
		return nil, err
	}
	closes := map[market.Date]market.Paise{}
	for _, r := range rows {
		if r.Name == name {
			closes[r.Date] = r.Close
		}
	}
	return closes, nil
}

// regimeStates is the serene market regime at each date's close, built from the
// settlement data directory's index history. A date's state uses only that
// date and earlier, so a strategy reading the previous close sees nothing
// from the future.
func regimeStates(ctx context.Context, c config) (map[market.Date]string, error) {
	if c.Settlement == "" || c.Settlement == "last_bar" {
		return nil, errors.New("the regime filter needs settlement set to the NSE data directory")
	}
	cat, err := nse.LoadCatalog("configs/indices.yaml")
	if err != nil {
		return nil, err
	}
	store, err := data.Open(c.Settlement)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	rows, err := loadIndexRows(ctx, store)
	if err != nil {
		return nil, err
	}
	days := regime.Timeline(regime.NewPanel(rows, marketMeta(cat)))
	if len(days) == 0 {
		return nil, fmt.Errorf("no regime history in %s", c.Settlement)
	}
	out := make(map[market.Date]string, len(days))
	for _, d := range days {
		out[d.Date] = string(d.State)
	}
	return out, nil
}

func runResearch(ctx context.Context, action, path, holdoutPath string, unseal bool) error {
	c, spec, err := loadConfig(path)
	if err != nil {
		return err
	}
	holdouts, err := analytics.LoadHoldouts(holdoutPath)
	if err != nil {
		return err
	}
	unsealed, err := holdouts.Check(c.DataDir, spec.To, unseal)
	if err != nil {
		return err
	}
	if unsealed {
		fmt.Fprintf(os.Stderr, "UNSEALED: this run reads held-back data in %s, and the ledger records it\n", c.DataDir)
	}
	configSHA, err := analytics.FileSHA256(path)
	if err != nil {
		return err
	}
	costsSHA, err := analytics.FileSHA256(c.CostsFile)
	if err != nil {
		return err
	}
	r := researchRun{c: c, spec: spec, unsealed: unsealed, ledger: analytics.LedgerPath(c.DataDir),
		configPath: path, configSHA: configSHA, costsSHA: costsSHA}
	store, err := data.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	if spec.Closes, err = settlementCloses(ctx, c, spec); err != nil {
		return err
	}
	if _, swept := c.Sweep.Grid["regime"]; spec.Params["regime"] != 0 || swept {
		if spec.Regime, err = regimeStates(ctx, c); err != nil {
			return err
		}
	}
	// r was built from spec before the closes and regime were loaded.
	r.spec = spec
	metric := c.Sweep.Metric
	if metric == "" {
		metric = "sharpe"
	}
	switch action {
	case "backtest":
		return backtest(ctx, store, r)
	case "sweep":
		if len(c.Sweep.Grid) == 0 {
			return errors.New("sweep.grid is empty")
		}
		return sweep(ctx, store, r, metric)
	default:
		if len(c.Sweep.Grid) == 0 {
			return errors.New("sweep.grid is empty")
		}
		return walkForward(ctx, store, r, metric)
	}
}

// researchRun is one research command's settings and where it records trials.
type researchRun struct {
	c        config
	spec     analytics.Spec
	unsealed bool
	ledger   string

	configPath, configSHA, costsSHA string
}

// record adds the run's trials to the ledger and returns the strategy's total.
func (r researchRun) record(recs ...analytics.TrialRecord) (analytics.Provenance, error) {
	for i := range recs {
		recs[i].Config = r.configSHA
	}
	if err := analytics.AppendTrials(r.ledger, recs); err != nil {
		return analytics.Provenance{}, fmt.Errorf("trial ledger: %w", err)
	}
	n, u, err := analytics.TrialCount(r.ledger, r.spec.Strategy, r.spec.Underlying)
	if err != nil {
		return analytics.Provenance{}, fmt.Errorf("trial ledger: %w", err)
	}
	fmt.Printf("trials of %s on %s in %s: %d", r.spec.Strategy, r.spec.Underlying, r.c.DataDir, n)
	if u > 0 {
		fmt.Printf(", %d run(s) on held-back data", u)
	}
	fmt.Println()
	return analytics.Provenance{Trials: n, UnsealedRuns: u, Unsealed: r.unsealed}, nil
}

func backtest(ctx context.Context, store *data.Store, r researchRun) error {
	c, spec := r.c, r.spec
	o, err := analytics.Run(ctx, store, spec)
	if err != nil {
		return err
	}
	slip, err := analytics.SlippageSensitivity(ctx, store, spec, []float64{0, 1, 2, 3})
	if err != nil {
		return err
	}
	m := o.Metrics
	fmt.Printf("%s on %s, %s to %s (%d days)\n", spec.Strategy, spec.Underlying, spec.From, spec.To, m.Days)
	fmt.Printf("net ₹%s  gross ₹%s  charges ₹%s  return %.2f%%\n", m.Net, m.Gross, m.Charges, m.ReturnPct)
	fmt.Printf("sharpe %.2f  max drawdown %.2f%%  trades %d  win rate %.1f%%  profit factor %.2f\n",
		m.Sharpe, m.MaxDrawdownPct, m.Trades, m.WinRatePct, m.ProfitFactor)
	fmt.Printf("settled legs %d  unfilled orders %d  rejected orders %d\n", m.SettledLegs, m.Unfilled, m.Rejected)
	prov, err := r.record(analytics.Record("backtest", spec, m, 1, r.unsealed, analytics.Revision(), time.Now()))
	if err != nil {
		return err
	}
	reportPath := filepath.Join(c.ReportDir, fmt.Sprintf("%s-%s.html", spec.Strategy, spec.Underlying))
	if err := analytics.WriteReport(reportPath, o, slip, prov); err != nil {
		return err
	}
	manifest := analytics.NewManifest(o, prov, r.configPath, r.configSHA, r.costsSHA, c.DataDir, time.Now())
	if err := analytics.WriteManifest(strings.TrimSuffix(reportPath, ".html")+".json", manifest); err != nil {
		return err
	}
	fmt.Println("report:", reportPath)
	return nil
}

func paramString(p strategy.Params) string {
	return strings.TrimPrefix(fmt.Sprint(map[string]float64(p)), "map")
}

func sweep(ctx context.Context, store *data.Store, r researchRun, metric string) error {
	c, spec := r.c, r.spec
	combos := analytics.Grid(c.Params, c.Sweep.Grid)
	trials, err := analytics.Sweep(ctx, store, spec, combos)
	if err != nil {
		return err
	}
	rev, now := analytics.Revision(), time.Now()
	recs := make([]analytics.TrialRecord, 0, len(trials))
	for _, t := range trials {
		v := spec
		v.Params = t.Params
		recs = append(recs, analytics.Record("sweep", v, t.Metrics, 1, r.unsealed, rev, now))
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "params\tnet\tsharpe\tmax dd\ttrades\twin rate\tpf")
	for _, t := range trials {
		m := t.Metrics
		fmt.Fprintf(w, "%s\t₹%s\t%.2f\t%.2f%%\t%d\t%.1f%%\t%.2f\n", paramString(t.Params), m.Net, m.Sharpe, m.MaxDrawdownPct, m.Trades, m.WinRatePct, m.ProfitFactor)
	}
	w.Flush()
	if best, ok := analytics.Best(trials, metric); ok {
		fmt.Printf("\nbest of %d by %s: %s\n", len(trials), metric, paramString(best.Params))
		fmt.Println("This is in-sample and the best of many tries, so expect it to be overstated. Run walkforward next.")
	}
	_, err = r.record(recs...)
	return err
}

func walkForward(ctx context.Context, store *data.Store, r researchRun, metric string) error {
	c, spec := r.c, r.spec
	combos := analytics.Grid(c.Params, c.Sweep.Grid)
	wf, err := analytics.RunWalkForward(ctx, store, spec, combos, metric, c.WalkForward.TrainDays, c.WalkForward.TestDays)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "test window\tchosen params\ttrain sharpe\ttest sharpe\ttest net")
	for _, x := range wf.Windows {
		fmt.Fprintf(w, "%s to %s\t%s\t%.2f\t%.2f\t₹%s\n", x.TestFrom, x.TestTo, paramString(x.Params),
			x.InSample.Sharpe, x.OutOfSample.Sharpe, x.OutOfSample.Net)
	}
	w.Flush()
	m := wf.Combined
	fmt.Printf("\nout of sample, %d windows, %d combinations per window:\n", len(wf.Windows), wf.Trials)
	fmt.Printf("net ₹%s  charges ₹%s  sharpe %.2f  max drawdown %.2f%%  trades %d  win rate %.1f%%\n",
		m.Net, m.Charges, m.Sharpe, m.MaxDrawdownPct, m.Trades, m.WinRatePct)
	// Every combination was scored on every training window to choose parameters.
	v := spec
	v.Params = nil
	_, err = r.record(analytics.Record("walkforward", v, m, wf.Trials*len(wf.Windows), r.unsealed, analytics.Revision(), time.Now()))
	return err
}
