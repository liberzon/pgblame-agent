# pgblame-agent

Source for the **pgblame** Postgres-monitoring agent. A small Go binary in
a 25 MB Docker image that samples
[`pg_stat_statements`](https://www.postgresql.org/docs/current/pgstatstatements.html)
once a minute and ships per-query deltas to the
[pgblame.com](https://pgblame.com) dashboard, where deploy webhooks join
them to the commit that caused each regression.

The hosted dashboard is closed source. **This agent — the only thing that
ever touches your database — is open.**

[![image](https://img.shields.io/badge/image-ghcr.io%2Fliberzon%2Fpgblame--agent-1f6feb)](https://github.com/liberzon/pgblame-agent/pkgs/container/pgblame-agent)
[![license](https://img.shields.io/badge/license-MIT-green)](LICENSE)

---

## What it actually does

```
                            postgres
                              │
                              │  SELECT … FROM pg_stat_statements        (every 60s)
                              ▼
   ┌──────────────────────────────────────────────────────────┐
   │ pgblame-agent  (this repo)                                │
   │                                                           │
   │  • per-query delta vs. previous tick                      │
   │  • SHA-256 hash + first 200 chars of normalized query     │
   │  • SQLite buffer at /var/lib/pgblame/agent.db             │
   │                                                           │
   └────────────────────────┬──────────────────────────────────┘
                            │ HTTPS, Bearer pgb_…
                            ▼
                 https://pgblame.com/v1/snapshots
```

It never reads your application data. The role it runs as needs nothing
beyond `pg_read_all_stats`. The full SQL is in
[`internal/collector/collector.go`](internal/collector/collector.go) — about
40 lines.

## Run

```sh
docker run -d \
  --name pgblame-agent \
  --restart unless-stopped \
  -e PGBLAME_DATABASE_URL="postgresql://pgblame_reader:…@host:5432/postgres?sslmode=require" \
  -e PGBLAME_TOKEN="pgb_…" \
  -v pgblame-data:/var/lib/pgblame \
  ghcr.io/liberzon/pgblame-agent:latest
```

Get a token from [pgblame.com](https://pgblame.com) by creating a project.
Provider-specific setup walkthroughs:

- [Supabase](https://pgblame.com/docs/setup-supabase)
- [Neon](https://pgblame.com/docs/setup-neon)
- [AWS RDS / Cloud SQL / Azure](https://pgblame.com/docs/setup-cloud)
- [Self-hosted](https://pgblame.com/docs/setup-self-hosted)

## Configuration

| env var | required | default | description |
|---|---|---|---|
| `PGBLAME_DATABASE_URL` | yes | — | libpq-style Postgres URL with `sslmode=require` recommended |
| `PGBLAME_TOKEN` | yes | — | `pgb_…` token from your pgblame project |
| `PGBLAME_DASHBOARD_URL` | no | `https://pgblame.com` | override for self-hosted dashboards |
| `PGBLAME_SAMPLE_INTERVAL_SECONDS` | no | `60` | sampling cadence (30–600) |
| `PGBLAME_DATA_DIR` | no | `~/.pgblame` (or `/home/nonroot/.pgblame` in image) | where the SQLite buffer lives |

## CLI

```
pgblame run                # start sampling
pgblame test-connection    # one-shot connection check, prints role + extension status
pgblame version
```

## Build from source

```sh
go build -o pgblame ./cmd/pgblame
```

Pure-Go: uses [`pgx/v5`](https://github.com/jackc/pgx) for Postgres and
[`modernc.org/sqlite`](https://gitlab.com/cznic/sqlite) so the resulting
binary is fully static and CGO-free.

## License

MIT. See [LICENSE](LICENSE).
