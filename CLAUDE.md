# marquee-glue: agent rules

- Self-hosted HTTP server for Marquee (scrub pictures, Jellyfin/Emby, TMDB/OMDb, later Radarr). Build plan and API: the spec at `marquee/glue/spec.md` in the project files.
- **No unit tests, ever.** Never write test files or harnesses. Verify live (run the binary, `curl` it, check the log) and say what was not verified. `go build ./... && go vet ./...` must pass.
- **Go stdlib first.** No web framework, no database. Add a dependency only when the stdlib cannot do the job, and say why in the PR.
- **Apache-2.0** for all our code. Anything copied from a GPL project must be listed in `NOTICE.md` and keep its licence.
- **Never log stream URLs.** Log the host only. This includes the `?url=` query of `/scrub` and any URL carrying a media-server key.
- **Keys and tokens are never committed.** Not in code, docs, examples or the Dockerfile; examples use placeholders. Secrets come from environment variables.
