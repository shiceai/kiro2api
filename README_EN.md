<h1 align="center">KIRO2API</h1>

<p align="center"><strong>Turn a pool of Kiro accounts into a schedulable, observable Anthropic-compatible API gateway</strong></p>

<p align="center"><a href="README.md">简体中文</a> | English</p>

> **In development and not usable yet.** The code starts from [agy2api](https://github.com/shiceai/agy2api)
> (an Antigravity account pool gateway) and its upstream is being replaced with Kiro. Until that is done the program
> still behaves like agy2api, and the documents in `docs/` have not been updated.

Goal: manage multiple Kiro accounts (Kiro API keys first) with account selection, cooldown recovery, failover and quota
avoidance, expose the Anthropic Messages API (Claude Code and similar clients connect directly), and ship with an admin console.

> **Risk notice**: this project reaches AWS's Kiro / Amazon Q APIs through Kiro accounts. This may violate Kiro's terms
> of service, and accounts may be restricted or banned. For learning and technical research only; use at your own risk.

## Development

```bash
# Full check (gofmt, go vet, staticcheck, go test, frontend type check)
bash scripts/check.sh

# Build (frontend + backend, outputs bin/kiro2api)
bash scripts/build.sh
```

Listens on `127.0.0.1:8250` by default; environment variables use the `KIRO2API_` prefix.

## License

[MIT](LICENSE)
