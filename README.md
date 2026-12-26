# serene

Research and trade Indian index options in Go. Strategies are written once and
run unchanged in backtests, and later on paper and live.

**Status:** research works on synthetic data and real NIFTY options, broker
login works, and `serene manual` trades Nifty options by hand. Paper trading and live trading are not built yet, and those commands
only return an error. See `docs/roadmap.md`.

## Quick start

Requires Go 1.27 and a C compiler, because the DuckDB driver uses CGO.

```sh
go build -o serene ./cmd/serene
./serene research synth --from 2026-08-03 --to 2026-11-30
./serene research backtest --config configs/run.yaml      # writes reports/*.html
./serene research sweep --config configs/sweep.yaml
./serene research walkforward --config configs/sweep.yaml
```

Synthetic data is a fairly priced random walk, so no strategy has an edge on
it. Use it to test the system, never to judge an idea.

## Broker login

Upstox, Zerodha and ICICI Breeze tokens expire every morning (03:30 and 06:00
IST), so log in once a day. Tokens can place real orders, so they're encrypted
with `SERENE_TOKEN_KEY` before being stored in Postgres, and never shown in the
terminal or logs. `serene auth` serves the login page on 127.0.0.1:8080 and opens it.

serene is the only place logins are made. The logins hearth trades with are
pushed to hearth, which stores them in its own token store.

Setup:

1. Copy `.env.example` to `.env` and fill it in.
2. Register a redirect URL with each broker's app. With these, a login finishes
   by itself while the page is open:
   - `http://127.0.0.1:8080/callback/upstox`
   - `http://127.0.0.1:8080/callback/zerodha`
   - `http://127.0.0.1:8080/callback/breeze` (Breeze sends `apisession`)

   You can use another URL if you can copy the token from it. This project's
   Upstox app uses `https://httpbin.org/get`. For Upstox, set
   `UPSTOX_REDIRECT_URI` to exactly the registered value, because it's sent with
   every login. A mismatch gives `UDAPI100068`, and `serene auth` prints the value
   it's using so you can compare.

   Login codes pass through httpbin, a third party, so switch to the local URL
   before live trading.

Daily use:

```sh
./serene auth                  # the login page (--no-open: don't open the browser); Ctrl+C stops it
./serene auth status           # shows each login, never the token
./serene auth logout upstox    # revokes the token at the broker and deletes it
./serene auth push zerodha     # sends a stored login to hearth again
./serene auth pull             # copies hearth's logins here (or name brokers: auth pull fyers)
./serene auth --hearth=false   # logs in without pushing to hearth
```

The page says in one line which brokers still need today's login, and lists
each one: who's logged in, how long the token has left (the bar under it), and
where the login was sent. **Log in** opens the broker's page in a new tab. With a
local redirect URL the login finishes by itself and that tab comes back to the
page; otherwise paste the token from the redirected URL (`code` for Upstox,
`request_token` for Zerodha, `apisession` for Breeze), or the whole URL, into
the broker's row and press **Finish login**. Paste it quickly: these tokens are
short lived, and Upstox's works only once. A Zerodha login between 06:00 and
07:30 IST is refused before the token is spent: Zerodha's daily logout can still
wipe it.

After a Zerodha or Upstox login, serene pushes it to hearth through Systems
Manager (AWS profile `iac`, `ap-south-1`): it seals the token with hearth's own
`SERENE_TOKEN_KEY` (from `deploy/hearth/server.env`), so the command, which
Systems Manager keeps in its history, never carries the token in the clear.
hearth runs `serene auth put` with it, which stores it. A push that fails leaves the local login in place and says to
retry with **Send again** on the page, or `serene auth push`. Breeze and Fyers stay on this machine.

### Morning logins on hearth

`serene auth auto` logs in by itself to every broker whose login is in `.env`,
and skips one whose stored login lasts the trading day (`--force` logs in
anyway, `--show` shows Chrome's window instead of running it headless,
`--slack` posts failures to `SLACK_ALERT_CHANNEL`). On hearth the
serene-autologin timer runs it weekdays at 07:45 IST and again at 08:30, the
retry; a login isn't tried twice in one run, so a wrong password can't lock
the account.

- Fyers: `FYERS_CLIENT_ID`, `FYERS_PIN`, `FYERS_TOTP_KEY`, through Fyers's
  TOTP login API, no browser (with `FYERS_SECRET` and `FYERS_REDIRECT_URI`).
- Upstox: `UPSTOX_MOBILE`, `UPSTOX_PIN`, `UPSTOX_TOTP_KEY`, typed into Upstox's
  login page in a headless Chromium (with the Upstox API keys and redirect URI).
- ICICI: `BREEZE_USER_ID`, `BREEZE_PASSWORD`, `BREEZE_TOTP_KEY`, typed into the
  Breeze login page the same way.

A `*_TOTP_KEY` is the base32 secret the broker shows when its authenticator
TOTP is set up (the text under the QR code). Zerodha has no automatic login:
Kite Connect's terms don't allow one, so it is still `serene auth` by hand.
When a broker changes its login page the login fails, saying which step it got
to and what the page said.

`serene auth pull` brings those logins to this machine, so it needs none of its
own: it reads hearth's stored tokens through Systems Manager, still sealed with
hearth's key, and stores them here. It skips an expired login and keeps a login
here that is as new or newer. A new Fyers login starts the missing-data download
(`serene fyers watch`) in the background, as a login on the page does.

### Market data on hearth: Fyers

Since 2026-12-22 hearth's jobs (stbt, cloudmom, ironfly, legsell, oflow, edge,
SD calls, scans, levels, market roc, the tick recorder, the depth test and the
manual desk's contract list) read their market data from Fyers, not Kite, so
no job needs the daily Zerodha login. `fyers.Feed` answers Kite's calls in
Kite's shapes: instrument lists from Fyers' symbol masters (Kite and Fyers name
NFO, BFO and MCX contracts alike; indices by NSE's names, "NIFTY 50"), candles
from Fyers' history, and quotes and ticks from Fyers' data socket
(`internal/fyers/datasocket.go`, ported from the fyers_apiv3 SDK). An
instrument token is a Fyers fyToken. Each job paces itself to 5 requests a
second and 200 a minute, under the account's cap with several running at once.

Orders still go to Zerodha: the stbt and cloudmom `--live` switches, the MCX
futures buttons and the manual desk's Zerodha broker log in to Kite only then.
`serene etf` and `serene mcx fetch` (run here by hand) still read Kite.

`serene feed kitemap`, run once on hearth at the switch with that day's Zerodha
login, saves every Kite token's symbol in `data/kite-tokens.json`, so a
position opened on a Kite token is still priced from Fyers.

Code gets a token with `auth.Load(ctx, store, "upstox")`. Trading should also
check `Token.ValidThrough` so a token can't expire during the session.

To run the Postgres tests, set `SERENE_TEST_DATABASE_URL`; they use a temporary
schema.

## Manual trades

`serene manual` serves the manual trades page that used to be project_calm's
(`internal/manual`, the page in `web/`). It places **real orders** on Zerodha,
Upstox, Fyers and ICICI (Breeze), using the day's logins. Fyers and ICICI start
unticked. ICICI takes no market orders: "at market" there is a LIMIT 5% through
the LTP. Fyers has no charges API, so its rows show P&L without charges.

- **Trade a Nifty strike.** Pick the expiry, strike, CE / PE, a limit price
  (empty: at market), the target as a % net of charges, the capital, and the
  brokers. Each broker buys as many lots as the capital covers, or its free
  margin when that's less, after the broker's charges. The buy is split at the
  freeze quantity, into at most 10 orders. What hasn't filled at the limit in
  `--limit-wait` (60 s) is cancelled. The target is a resting LIMIT sell at the
  price that nets the target after charges both ways. There's no stop, and the
  product is intraday (MIS / I). At 15:20 the page squares off whatever manual
  position is still open while it runs, and the broker does it if the page
  isn't running.
- **Open F&O positions** on both accounts, whoever opened them. **Exit**
  cancels the contract's pending orders, then squares it off at market.
- **Today's trades**, read live from each broker's tradebook. Each position has
  its orders, the broker's P&L, its own charges (Kite's contract note, Upstox's
  brokerage API) and net. **By** names the strategy from the order tag, with
  `serenemanual` shown as manual and `hmr…` as nifty_hma_retest. A manual
  trade shows its target and a **Sell now** button.

Nothing is stored: a manual trade is a position whose orders carry the
`serenemanual` tag. Nifty's contracts and the at-market LTP come from Upstox,
and Kite's trading symbols from its instrument list.

Locally there's no password. The server listens only on a loopback address and
refuses anything else. It checks the Host header, and only takes JSON POSTs from
its own origin.

On hearth it's the home page, **https://hearth.naveenkumar.dev/**, behind a
login: a password and a TOTP code from an authenticator app. `serene-manual`
runs `serene manual --public=hearth.naveenkumar.dev --slack`, and host.sh points
Caddy's unclaimed paths at it. The session cookie lasts until 06:00 IST. Five
wrong tries lock the login for a minute, doubling up to 16. To set it up:

1. `./serene manual setup` asks for the password and prints
   `SERENE_MANUAL_PASSWORD` (a PBKDF2 hash) and `SERENE_MANUAL_TOTP`. Add the
   TOTP key to the authenticator app.
2. Put both, with `FYERS_APP_ID`, `BREEZE_API_KEY` and `BREEZE_API_SECRET`, in
   `deploy/hearth/server.env`, then run `deploy/hearth/env.sh` and
   `deploy/hearth/deploy.sh`.
3. Each morning `serene auth` pushes the Zerodha login to hearth (`serene
   auth push` again if one was missed); Upstox, Fyers and Breeze log in on
   hearth by themselves (Morning logins, above).

Changing the password, or SERENE_TOKEN_KEY, ends every session.

```sh
./serene manual                # http://127.0.0.1:8767
./serene manual --slack        # also posts buys and square-offs to SLACK_CHANNEL
./serene manual setup          # the public page's password and TOTP
```

The page is in `web/`. `web/dist` is committed, so `go build` doesn't need Node.
After changing it, run `npm run build` in `web/` (`npm test` runs its tests).

## Real data

Downloads expired NIFTY options from Upstox into `data/upstox`. It needs the
Upstox Plus plan and a login from today.

```sh
./serene research fetch       # safe to rerun: finished expiries are skipped
./serene research coverage    # shows what's missing
```

A full download takes hours. If the token expires or the job stops, run
`serene auth`, then the same command, and it carries on. To backtest on this data,
set `data_dir: data/upstox` and `settlement: data/market` in your config, so
expiries settle at NSE's official close.

Data from 2026-05-01 is held back (`configs/holdout.yaml`): research runs that
reach it are refused. Keep it for one final check of a strategy whose design is
frozen, with `--unseal`, which is recorded. Every run is also logged to
`data/upstox/trials.jsonl`, and reports show how many parameter sets have been
tried for that strategy.

## Fyers data

Fyers holds expired options and futures as 1-minute bars with OI: NIFTY and
stocks from 2018-10-25, FINNIFTY from 2021-01, MIDCPNIFTY from 2022-01,
NIFTYNXT50 from 2024-05, BANKEX from 2023-07-28 and SENSEX from 2023-08.
Everything goes to `~/INSIGHTS/fyers`
(`configs/fyers.yaml`), in the same Parquet layout as `data/upstox`. It needs
the Prime plan; `plan: standard` keeps to Standard's caps instead. Set
`FYERS_APP_ID`, `FYERS_SECRET` and `FYERS_REDIRECT_URI` in `.env`, then log in
with `serene auth`.

```sh
./serene fyers lots       # NSE/BSE F&O bhavcopies -> lots, strikes, prices, universe.csv
./serene fyers all        # everything, for days: indices then every F&O stock since 2018
./serene fyers probe      # what history Fyers really serves (probe.parquet)
./serene fyers index      # 1m and daily spot bars from 2017-10
./serene fyers backfill   # expired options and futures, newest expiry first; safe to rerun
./serene fyers update     # daily after the close, after fyers lots (stocks need its fresh prices)
```

`fyers lots` reads what Fyers doesn't say from the exchanges' daily F&O files,
kept under `bhav_fo/`:

- **Lots.** UDiFF files (NSE from 2024-07-08, BSE from 2024-01) state each
  contract's lot. Before that, NSE's market activity report gives each future's
  traded quantity and contracts, whose ratio is the lot (`nse_mkt`), and weekly
  options take their monthly's. A turnover estimate (`nse_derived`) is the last
  resort, and SENSEX 10 / BANKEX 15 are assumed before BSE's archive (`manual`).
  Upstox's exact lots win where `data/upstox` has them. Every lot row records
  its source.
- **Universe.** `universe.csv` lists every stock with options on any day since
  2018-10, including those since dropped or delisted, which `stocks_file` adds
  to the download. Fyers no longer lists a delisted stock (HDFC, MINDTREE,
  CADILAHC), but it still serves the contracts by ticker, so their expiries
  and strikes come from the bhavcopy (`"source": "bhavcopy"` in the manifest).
- **Prices.** Fyers' stock spot history is split-adjusted (IRCTC's 2021 spot
  reads 740 against a future at 3,700), so a stock's strikes are chosen around
  its unadjusted near-month future close from the bhavcopy. The stored stock
  spot bars are still Fyers' adjusted ones; use the futures for an unadjusted
  underlying.

`fyers all` sleeps to the next day when the daily budget is spent. When the
token expires (06:30 IST daily) it posts to Slack (`SLACK_TOKEN`,
`SLACK_ALERT_CHANNEL`, else `SLACK_CHANNEL`) and resumes once `serene auth` has stored a new token. The
client stays under the plan's rate limits and stops on a rate-limit error,
because Fyers blocks the account for the day after repeated breaches; daily
usage is kept in `fetch/usage.json`. An expiry with no known lot is skipped and
left unfinished; `serene fyers lot --underlying NAME --from DATE --size N` adds
one. Stocks are stored under a safe name (`M&M` as `M_M`). To backtest, set
both `data_dir` and `settlement` to the Fyers directory. Expiries then settle at
Fyers' daily index close, which is also the only settlement source for SENSEX.

## ETF data

Daily and 1-minute history for every ETF traded on NSE, into `~/INSIGHTS/etf`,
grouped by the country of the fund's holdings (`us`, `hongkong`, `india`). It
needs a Kite or Upstox login from today, ideally both, and the bhavcopy store
from `serene equities fetch`.

```sh
./serene etf fetch                 # all of them; the first run takes hours, later ones bring files up to date
./serene etf fetch --symbols MON100,MAFANG
```

Files are `<country>/daily/<SYM>.parquet` and `<country>/1m/<SYM>.parquet`, with
prices in rupees, split-adjusted, and a `source` column. `universe.csv` lists each
ETF with every symbol and ISIN it has traded under, and `coverage.csv` what each
file holds. Kite only has a fund's history since its last rename, so the rest comes
from the bhavcopy (daily, adjusted for splits, `source = bhav_adj`) and from Upstox,
which keys by ISIN (1-minute, from 2022). Before 2022 a renamed fund's 1-minute
bars start at the rename. Windows already downloaded are kept in `<country>/raw/`,
so a stopped run carries on where it was.

## Backup

All data lives on the local disk: `data/` (equities, market, MCX from Kite,
Upstox, NSE, live and paper state) and `~/INSIGHTS/{fyers,etf}`. At the end
of the day, plug in the Seagate drive and mirror it there:

```sh
./serene backup --dry-run   # what would be copied or deleted
./serene backup             # data/ -> MARKET_DATA, ~/INSIGHTS/{fyers,etf} -> INSIGHTS/{fyers,etf}
```

It is an exact mirror (`rsync --delete`): files deleted locally go from the
drive too. It refuses to run if the drive is not mounted, or if a source is
missing, empty, or itself on the drive. Folders are in `configs/backup.yaml`.

## Daily market report

Stores every Nifty index from NSE's daily file and reports which sectors are
moving and what regime the market is in. It needs no broker login.

```sh
./serene market fetch               # backfills from 2012, safe to rerun
./serene market report              # writes reports/market/DATE.html
./serene market check               # data integrity and regime history
./serene market daily --slack       # fetch, report and post once per close
```

NSE publishes the file about 23:20 IST. To run it at 09:00 IST on Tuesday to
Saturday, and at next boot if the machine was off:

```sh
cp deploy/serene-market.* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now serene-market.timer
```

Slack needs `SLACK_TOKEN` and `SLACK_CHANNEL` in `.env`, and the app needs
`chat:write` and `files:write`. Each close posts one message: a chart card and the
full HTML report. The card is rendered with headless Chrome or Chromium, and if that
fails the summary goes out as text with an alert. Other failures post to Slack too:
to `SLACK_ALERT_CHANNEL` if it is set, as they do for every job, else to `SLACK_CHANNEL`.

The regime is **Bull**, **Neutral** or **Bear**, from seven checks on Nifty 500
scored -7 to +7. It enters Bull at +4 and Bear at -4, leaves at +1 and -1, and
changes only after 5 straight closes.

Read it as a description. It lags turns: in four of the five big falls since 2015
it left Bull 9-11% below the peak, and it confirmed Bear late, at -37% in March 2020 and on
the low in February 2025. Bear days were followed by gains more often than not, so
it's no signal to sell. Thresholds were set before looking at results, apart from
the exit rule, and five falls can't validate them.

## Stock prices

Stores NSE's daily bhavcopy: open, high, low, close, volume and turnover for every
security traded, from the first session on 1994-11-03. It needs no broker login.

```sh
./serene equities fetch             # backfills from 1994, safe to rerun
./serene equities adjust            # finds splits and bonuses, needs an Upstox login
./serene equities check --adjusted  # compares with Upstox daily candles
./serene equities daily             # fetch, then confirm any new splits or bonuses
```

Raw zips are kept in `data/equities/raw/` and rebuilt into
`data/equities/stocks/year=YYYY.parquet`, with prices in paise as traded. Stocks
are in series EQ, BE, BZ, SM and ST; the file also holds bonds, gold bonds and units.

Prices aren't adjusted for corporate actions, and NSE's previous close isn't
either, so `adjust` compares each listed stock with Upstox's adjusted daily
candles: their ratio steps on each ex-date. A step that is a split or bonus
ratio, such as 1/2 for a 1:1 bonus or 1/5 for a split from ₹10 to ₹2, is
snapped to it exactly. Any other step of 3% or more is kept as `other`: a
demerger, a rights issue, or a dividend large enough for Upstox to adjust, as
with Coal India's in November 2023. Results go to `data/equities/adjust/events.parquet` and `factors.parquet`:

```sql
-- factor_all also counts the other events; a stock with none has no rows
SELECT s.date, s.close / 100 * coalesce(f.factor, 1) AS close
FROM 'data/equities/stocks/*.parquet' s
LEFT JOIN 'data/equities/adjust/factors.parquet' f
  ON s.symbol = f.symbol AND s.date BETWEEN f.from_date AND f.to_date
WHERE s.symbol = 'RELIANCE' AND s.series = 'EQ'
```

Limits: Upstox's daily history starts in 2003, so earlier events are missing, though
later ones still adjust earlier prices. Delisted stocks aren't adjusted. A
renamed stock is followed through its ISIN, which the files carry from
2011-06-22 (INFOSYSTCH became INFY then). Telling a demerger from a bonus by
price alone can fail when the two ratios lie within 0.3%.

The daily job marks stocks that open and close below 0.92 or above 1.9 times
their last close, or change ISIN, and checks them against Upstox. Upstox tokens
expire at 03:30 IST, so it confirms them only on days you have run `serene auth`;
until then they wait. To run it at 19:30 IST on weekdays:

```sh
cp deploy/serene-equities.* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now serene-equities.timer
```

## Weekly dependency upgrade

`deploy/upgrade.sh` moves the Go modules and the web page's npm packages to
their latest releases (npm majors included, pinned exactly) in a throwaway
worktree off `origin/main`, so the checkout's own changes are left alone. If
the Go build, vet and tests and the web tests and build pass, it commits,
pushes to main, deploys to hearth, rebuilds `~/.local/bin/serene` and
fast-forwards the checkout. Success, failure, "nothing new" and an expired AWS
login all go to `SLACK_ALERT_CHANNEL`. It runs on Sundays at 10:00 IST, and it
skips a catch-up run that lands in weekday market hours:

```sh
cp deploy/serene-upgrade.* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now serene-upgrade.timer
systemctl --user start serene-upgrade   # run it now
```

## hearth

`deploy/hearth/` deploys serene to hearth, the shared AWS host from the iac
repo, and installs whatever `serene-*` timers sit in that directory. None do
now: the MCX hourly Slack pulse was removed on 2026-11-11, and a deploy stops
and deletes any installed unit the release no longer ships.

```sh
(cd ../iac && iac serene up)          # once: bucket, policy, serene user and database
cp deploy/hearth/server.env.example deploy/hearth/server.env   # fill it in
deploy/hearth/env.sh                  # .env -> SSM /serene/env
deploy/hearth/deploy.sh               # HEAD -> hearth
```

## We trade (Telegram)

Records the "We trade" channel's own trades; nothing here places an order. Telegram is read as your
own account, because a bot sees a channel only if its admin adds it, and nothing is sent or marked as
read.

```
serene telegram login                 # once; needs TELEGRAM_API_ID and TELEGRAM_API_HASH in .env
serene telegram day 2026-12-15        # posts.json and photos -> ~/INSIGHTS/wetrade/2026-12-15/
serene telegram trades 2026-12-15     # check trades.json there; --sheet writes the We Trade sheet
```

The strikes and prices are only in the photos, so `trades.json` is written by hand from them (ask
Claude Code). `trades` works out the P&L from its prices and compares it with the realised total on the
channel's screen. `secrets/telegram.session` is a full login to the account: don't copy it.

## Daily pull of the followed channels

`serene posts pull` saves the last NSE session's posts and photos of We trade, Trader's Edge and
Multi-Asset Trading with SD, each once (`--force` pulls again). For the two on WhatsApp it reads from
the trading day before, whose evening posts came after that day's pull. The local serene-posts-pull
timer (`deploy/`, in `~/.config/systemd/user`) runs it at 15:45 IST on trading days, or when the machine
is next on, opening a Chrome window for WhatsApp; failures go to `SLACK_ALERT_CHANNEL`. One or two messages WhatsApp
leaves blank after three tries are only a warning there, with their id, day and place: the next pull reads them again.

The local serene-aws-login timer reminds you at 15:35 IST on trading days, on the desktop and in
`SLACK_ALERT_CHANNEL`, to run `aws sso login --profile iac` before the 16:00 pulls from hearth.

## Trader's Edge and Multi-Asset Trading with SD (WhatsApp)

One run saves the posts and photos of the group and of the channel; it sends nothing. It reads WhatsApp Web in a Chrome window of its
own and breaks when WhatsApp changes that page. Opening the chat marks it as read.

```
serene whatsapp login                 # once: scan the QR code, then close the window
serene whatsapp day 2026-12-17        # whatsapp.json and wa-*.jpg -> ~/INSIGHTS/{traders-edge,multi-asset-sd}/2026-12-17/
serene whatsapp all --since 2026-12-01  # every day from then; without --since, all the page still shows
serene whatsapp day --only multi-asset-sd
```

`~/.local/share/serene/whatsapp-chrome` is a full login to the account: don't copy it.

The channel's calls are written by hand from its charts into `~/INSIGHTS/multi-asset-sd/calls.json` (ask
Claude Code). `serene paper sd` follows each one from the minute after its post and fills the Multi-Asset
Trading with SD sheet: Trades has the positions he says he took, Watchlist the rest. `deploy/hearth/edge.sh`
runs it after the Traders Edge trades. He posts no exits; the stop is the "Max stop" in his chart's table,
unless he wrote one.

## NIFTY leg selling (paper)

`serene paper legsell` forward tests backtest101's frozen rules; it places no orders. At 09:30 it picks the
call and the put nearest ₹100 (strikes in 100s, ₹90–130 first) of the first expiry after today. It sells each
one after a 1m close 3% below its 09:30 price, stops it on a 1m close 30% above its sale price, and closes
what is left at 09:25 the next trading day. Sales fill at the live bid and exits at the ask. Size is ₹10 lakh
× 2% ÷ 200 points: 1 lot at 65.

hearth runs it every minute (`serene-legsell.timer`). Every leg is in `data/live/legsell.json` and the
[NIFTY Leg Selling](https://docs.google.com/spreadsheets/d/1z3Cmno5twGQ7cayE0XY78i8BpOdETKSVzXeJYpYGX0Q) sheet;
failures go to `SLACK_ALERT_CHANNEL`. `--check` shows the next expiry, prices and open legs.

## Order-flow bear spreads (paper)

`serene paper oflow` forward tests the order-flow terminal in `~/Workspace/order-flow` (Tredye Flow Alerts)
from 2026-12-23; it places no orders. At 09:20 it ranks every F&O stock (NFO futures with an NSE equity,
~218) by the terminal's **Strongest Flow**, ported to Go in `internal/oflow`:

- five checks: price vs VWAP (Kite's average price), price vs point of control, buy %, CVD, and book
  imbalance (Kite's total bid vs offer quantity; with no book, the sign of the day's change stands in);
- POC, CVD and buy % come from each stock's 1-minute bars since 09:15 (the terminal's own bar fallback,
  the tick rule), not its live aggressor classifier, so the picks can differ slightly from its screen;
- strength 0–100 scaled by the universe's 90th percentiles; bears are stocks down on the day, ordered by
  bearish flow, bearish checks, strength, rupees sold, then the bigger fall.

The top two bears (skipping any down 10%+, the terminal's event risk) each get a 1-lot put spread of the
first expiry after today: buy the put nearest the price, sell the next listed strike below. Entry is at the
live ask and bid once the ranking is done (~09:21:45), retried until 09:30; both close at 15:15 at the bid
and ask (last price if none by 15:25). No stop, no target.

hearth runs it every minute 09:20–15:25 (`serene-oflow.timer`). Every day is in `data/live/oflow.json`
and the [Order Flow Bear Spreads](https://docs.google.com/spreadsheets/d/1mBjHJjFwZmOlmyYgXdgeycb2qoQXW0CFgET2NNCS1lI)
sheet (Trades, Daily, Ranking, Summary); failures go to `SLACK_ALERT_CHANNEL`. `--check` ranks now, or a
past minute with `--at "2026-12-22 09:20"` (bars only, ~3 minutes), and shows the spreads it would buy.

`internal/oflow/testdata/golden.json` is a fixed random universe run through the terminal's own
`tapeFlowStats`, `scoreAndRankUniverse` and FLOW_SCORE comparator; the Go port must match it exactly.

## Expiry-day momentum (paper)

`serene paper expmom` forward tests, from 2026-12-29 and with no orders, the one setup from the 2026 tradebook
study that held up in every year of 2022–2025. On the days NIFTY or SENSEX options expire:

- a second after each minute, 09:21 to 15:01, it buys the first out-of-the-money call or put whose price is up
  more than 20% in 5 minutes (₹5 or more), about ₹1 lakh of premium, one trade at a time and the first two a
  day in each index;
- it sells 10% below the entry, or, once 2.2% up, 3% below the highest price, or at 15:20.

It buys at the ask and sells at the bid of live Fyers ticks, on the tick that hits the level. The backtest made
+1.4% a trade with each 1-minute bar's high and low taken against it and +4.5% taken for it, was the best of 640
versions, and is gone at 1% slippage each side, so this measures the real fills. Judged once, at 100 trades:
average return after charges above zero with t of 2 or more, and drawdown under 10% of ₹16 lakh.

hearth runs it as a service (`serene-expmom.service`), idle on other days. State is in `data/live/expmom.json`,
traded contracts' ticks in `data/expmom/<day>/`, and every trade in the
[Expiry Momentum (paper)](https://docs.google.com/spreadsheets/d/1f-C0_7hAlCUKVjTdExuadTCR1cQ8o6Khx2oNr6FuN4E)
sheet (Trades, Daily, Summary); failures go to `SLACK_ALERT_CHANNEL`. `--check` shows the next expiries and
contracts, `--probe 5s` their live quotes. `internal/paper/testdata/expmom_golden.json.gz` has four backtest days
whose signals the Go rule must match.

## Google Sheets

A service account (`secrets/google-sheets.json`, hearth's `GOOGLE_SHEETS_*`) fills the sheets. It has no
Drive storage, so new sheets are made as you, in one Drive folder, and shared with it. Set up once, in
the service account's Google Cloud project:

1. Enable the Google Drive API and the Google Picker API.
2. Google Auth platform: set up the consent screen (External) and publish the app. In "Testing", Google
   ends the login after 7 days.
3. Clients > Create client > Desktop app; save its JSON as `secrets/google-client.json`.

```sh
serene google login                   # once: sign in and select the folder
serene google sheet "Name"            # makes it, or finds it again; prints the link
```

`secrets/google-user.token` reaches only that folder and the files serene made. It stays on this machine.

## Writing a strategy

Implement `strategy.Strategy` in `internal/strategies`, and add it to the
registry in `strategies.go`. `straddle.go` shows multi-leg selling, and
`breakout.go` shows using several timeframes.

- `OnBar` only ever receives closed bars.
- Orders fill at the next minute's open, plus slippage.
- `ctx.Chain` returns only contracts that have traded today.
- Since 2026-08-03 the index freezes from about 15:15 while options trade until
  15:40, so don't use `ctx.Spot` as a live level after 15:15.
- Close positions yourself. Anything open at expiry cash-settles at intrinsic
  value.

## Reading results

- **Slippage table:** bar data has no bid/ask, so fills are assumed. Distrust
  any result that fails at the 2× or 3× rows.
- **Sweeps** are in-sample and show the best of many tries. Only walk-forward
  results were not used to choose parameters.
- **Margin** is an estimate, not SPAN.
- **Multi-leg fills** are simultaneous, so legging risk is not modelled.
- **Order size** is not limited by traded volume.
- **Orders refused** lists rejections by reason. Add a `risk:` block to a config
  (see `configs/run.yaml`) to see what pre-trade limits would have stopped.
  Exits are never refused.
- **Trial count** on the report is every parameter set tried for the strategy on
  that data. The more tries, the more of the best result is luck.
- **`reports/*.json`** records the commit, config and cost hashes behind each
  report.

## Costs

`configs/costs.yaml` holds dated charges, and backtests stop with an error on
dates before its first period (2024-10-01). Add older rates to test earlier
history.
