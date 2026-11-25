# DeployPulse Nginx runtime preparation

Run the preparation command from the repository root before starting Compose.

```bash
mkdir -p data/secrets
install -m 0600 /dev/null data/secrets/grafana_admin_password
${EDITOR:-vi} data/secrets/grafana_admin_password
export DEPLOYPULSE_GRAFANA_UID="$(id -u)"
export DEPLOYPULSE_GRAFANA_GID="$(id -g)"
python3 deploy/nginx/prepare-runtime.py --apply
docker compose -f deploy/docker-compose.yml up -d
```

The default development paths are `data/`, `deploy/generated/nginx/`, and
`deploy/generated/targets/`. For production, pass
`--data-dir /srv/deploypulse/data` and
`--generated-dir /srv/deploypulse/deploy/generated` to the preparation command.
Compose accepts `DEPLOYPULSE_NGINX_RUNTIME_DIR`, `DEPLOYPULSE_TARGETS_DIR`, and
`DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE` for paths below `/srv/deploypulse`.
The SQLite directory, Nginx runtime directory, and targets directory must
share one filesystem for atomic runtime updates.

The setup command preserves an existing `deploy/generated/nginx/nginx.conf` and
all existing target files. It creates the external `deploypulse-net` network
only when `--apply` is supplied and rejects an existing network that does
not use the `bridge` driver, subnet `172.30.0.0/24`, and gateway `172.30.0.1`.

The initial Nginx configuration serves HTTP 200 on `GET /readyz`. `GET /api/ping`
returns HTTP 503 with `{"status":"unconfigured"}` until the first live proxy
configuration. The config's parent directory is mounted so the live file can be
replaced by an atomic rename.

The host secret is a nonempty regular file with mode `0600`. Compose exposes it at
`/run/secrets/grafana_admin_password`, and Grafana reads it through
`GF_SECURITY_ADMIN_PASSWORD__FILE`. Use the same non-root UID as the file's
owner for preparation and Compose. The default UID and GID are `1000:1000`.
