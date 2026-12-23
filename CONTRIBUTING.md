# Contributing

Issues and pull requests are welcome. For security problems, see [`SECURITY.md`](SECURITY.md) instead.

## Setup

You need Go 1.27, Node 26 with pnpm 11, and Docker with Compose. CI (`.github/workflows/ci.yml`) has the exact versions.

```sh
pnpm --dir panel install
make dev
```

`make dev` starts the local Postgres and test services (`dev/compose.yml`), applies the migrations, then runs Vite on :3000 and the API on :3001. Outside production the panel reads its secrets from plain environment variables; signing in needs `BETTER_AUTH_SECRET`, `BETTER_AUTH_URL`, `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET` and `GITHUB_WEBHOOK_SECRET` from your own GitHub App.

## Make targets

| Target | What it does |
|---|---|
| `make check` | Biome, TypeScript, `gofmt` and `go vet` |
| `make test` | Vitest and `go test` |
| `make test-int` | Integration and end-to-end tests; needs `make db-up` and Docker |
| `make gen` | Regenerates the sqlc, tygo and Drizzle output |
| `make fmt` | Formats the code |
| `make build` | Builds the panel and the agent |

Run `make check` and `make test` before you open a pull request.

## Rules

- **Migrations are append-only.** SQL in `db/migrations` is the source of truth. Never change an applied migration; add a new file.
- **Never edit generated files** (the sqlc output in `agent/internal/db`, the generated TypeScript contracts, `panel/src/server/db/generated`). Change the source and run `make gen`, then commit the result. CI checks that it matches.
- Keep the security boundaries listed in [`SECURITY.md`](SECURITY.md).
