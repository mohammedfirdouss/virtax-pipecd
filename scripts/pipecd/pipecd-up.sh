#!/usr/bin/env bash
# PipeCD control plane (docker compose, v0.57.0) + local git repo + pipedv1 (systemd) with the virtax plugin.
# Expects ~/pipecd-cp/bin/cpinit (built from cpinit.go), ~/piped/{pipedv1,virtax-plugin,waitapproval}
# (pipedv1 and waitapproval built from the pipecd v0.57.0 tag with Go 1.26.2), and
# ~/pipecd-cp/envoy/envoy-config.yaml (envoy-config.yaml here, from pipecd's quickstart).
# ADDR: the host address virtax listens on (as for scripts/cluster-setup.sh).
# REGISTRY_CREDENTIAL: id from scripts/cluster-setup.sh.
# VIRTAX_STATE: directory holding the cluster's `api-key` file, if it is not ~/virtax-cluster/.virtax-state.
# Safe to re-run: secrets, the piped registration and the git repo are kept.
set -euo pipefail
ADDR=${ADDR:?set ADDR to the host address virtax listens on}
VIRTAX_STATE=${VIRTAX_STATE:-$HOME/virtax-cluster/.virtax-state}
VIRTAX_KEY=$(cat "$VIRTAX_STATE/api-key")
CP=$HOME/pipecd-cp P=$HOME/piped V=v0.57.0 PROJECT=virtax
cd "$CP"; chmod -R a+rX envoy; umask 077; mkdir -p secret

[ -f admin-password ] || openssl rand -hex 16 > admin-password
[ -f .env ] || printf 'MYSQL_PW=%s\nMINIO_PW=%s\n' "$(openssl rand -hex 16)" "$(openssl rand -hex 16)" > .env
. ./.env
[ -f secret/encryption-key ] || openssl rand -hex 32 > secret/encryption-key
printf pipecd > secret/minio-access-key; printf %s "$MINIO_PW" > secret/minio-secret-key

cat > control-plane-config.yaml <<EOF
apiVersion: pipecd.dev/v1beta1
kind: ControlPlane
spec:
  datastore: {type: MYSQL, config: {url: "root:$MYSQL_PW@tcp(mysql:3306)", database: pipecd}}
  filestore:
    type: MINIO
    config: {endpoint: "http://minio:9000", bucket: pipecd, autoCreateBucket: true,
             accessKeyFile: /etc/pipecd-secret/minio-access-key, secretKeyFile: /etc/pipecd-secret/minio-secret-key}
  projects:
    - id: $PROJECT
      staticAdmin: {username: admin, passwordHash: "$(bin/cpinit hash < admin-password)"}
EOF

cat > docker-compose.yaml <<EOF
x-pipecd: &pipecd
  image: ghcr.io/pipe-cd/pipecd:$V
  restart: unless-stopped
  depends_on: {mysql: {condition: service_healthy}, minio: {condition: service_started}, cache: {condition: service_started}}
  volumes: ["./control-plane-config.yaml:/etc/pipecd-config/control-plane-config.yaml:ro", "./secret:/etc/pipecd-secret:ro"]
services:
  gateway:
    image: envoyproxy/envoy:v1.31.0
    restart: unless-stopped
    command: ["envoy", "-c", "/etc/envoy/envoy-config.yaml"]
    ports: ["127.0.0.1:8080:9090"]
    volumes: ["./envoy:/etc/envoy:ro"]
  pipecd-server:
    <<: *pipecd
    command: [server, --insecure-cookie=true, --cache-address=cache:6379, --config-file=/etc/pipecd-config/control-plane-config.yaml,
              --encryption-key-file=/etc/pipecd-secret/encryption-key, --log-encoding=humanize, --enable-grpc-reflection=false]
  pipecd-ops:
    <<: *pipecd
    command: [ops, --cache-address=cache:6379, --config-file=/etc/pipecd-config/control-plane-config.yaml, --log-encoding=humanize]
  cache: {image: "redis:5.0.5-alpine3.9", restart: unless-stopped}
  mysql:
    image: mysql:8.0.33
    restart: unless-stopped
    environment: {MYSQL_ROOT_PASSWORD: "$MYSQL_PW", MYSQL_DATABASE: pipecd}
    healthcheck: {test: ["CMD", "mysqladmin", "ping", "-h", "127.0.0.1", "-p$MYSQL_PW"], interval: 5s, retries: 30}
    volumes: ["mysql:/var/lib/mysql"]
  minio:
    image: bitnamilegacy/minio:2025.7.23-debian-12-r5
    restart: unless-stopped
    environment: {MINIO_ROOT_USER: pipecd, MINIO_ROOT_PASSWORD: "$MINIO_PW"}
    volumes: ["minio:/bitnami/minio/data"]
volumes: {mysql: {}, minio: {}}
EOF
docker compose up -d
until curl -sf -o /dev/null http://127.0.0.1:8080/; do sleep 3; done

# Register a piped and an API key once (writes piped-id, piped-key, api-key).
[ -f piped-id ] || until bin/cpinit init 127.0.0.1:8080 $PROJECT admin admin-password "$CP"; do sleep 5; done

# App config repo: bare ~/apps.git + working clone ~/apps.
if [ ! -d ~/apps.git ]; then
  git init -q --bare -b main ~/apps.git && git clone -q ~/apps.git ~/apps && mkdir ~/apps/paylane
  cat > ~/apps/paylane/app.pipecd.yaml <<'EOF'
apiVersion: pipecd.dev/v1beta1
kind: Application
spec:
  name: paylane
  pipeline:
    stages:
      - name: VIRTAX_REHEARSE
      - name: VIRTAX_POINT
      - name: VIRTAX_CANARY
      - name: VIRTAX_PROMOTE
      - name: WAIT_APPROVAL
        with: {approvers: [admin]}
  plugins:
    virtax:
      name: paylane
      image: @ADDR@:5000/paylane:v1
      port: 8080
      keepPoints: 3
      cpus: 1
      memoryMiB: 512
      data:
        mountAt: /var/lib/paylane
        sizeMiB: 64
      rehearse:
        command: ["paylane", "migrate"]
        timeout: 2m
        smoke:
          - path: /healthz
          - path: /receipts
            contains: receipts
      canary:
        httpPath: /healthz
        duration: 20s
        interval: 2s
        maxMemoryMiB: 200
        errorRate:
          max: 0.05
          probePath: /
EOF
  sed -i "s/@ADDR@/$ADDR/" ~/apps/paylane/app.pipecd.yaml
  git -C ~/apps add -A && git -C ~/apps -c user.name=pipecd -c user.email=pipecd@localhost commit -qm "Add paylane" && git -C ~/apps push -q origin main
fi

# piped
cat > "$P/piped.yaml" <<EOF
apiVersion: pipecd.dev/v1beta1
kind: Piped
spec:
  apiAddress: 127.0.0.1:8080
  projectID: $PROJECT
  pipedID: $(cat piped-id)
  pipedKeyFile: $CP/piped-key
  repositories:
    - {repoID: apps, remote: file://$HOME/apps.git, branch: main}
  plugins:
    - name: virtax
      port: 7002
      url: file://$P/virtax-plugin
      deployTargets:
        - name: virtax
          config:
            address: $ADDR:7400
            plaintext: true
            apiKeyEnv: VIRTAX_API_KEY
            network: paylane
            registryCredential: ${REGISTRY_CREDENTIAL:?set REGISTRY_CREDENTIAL}
    - name: waitapproval
      port: 7003
      url: file://$P/waitapproval
EOF
printf 'VIRTAX_API_KEY=%s\n' "$VIRTAX_KEY" > "$P/env"
sudo tee /etc/systemd/system/piped.service >/dev/null <<EOF
[Unit]
Description=PipeCD pipedv1 (virtax plugin)
After=docker.service network-online.target
[Service]
User=${USER:-$(id -un)}
WorkingDirectory=$P
EnvironmentFile=$P/env
ExecStart=$P/pipedv1 run --config-file=$P/piped.yaml --insecure=true --tools-dir=$P/tools --force-plugin-redownload=true --log-encoding=humanize
Restart=on-failure
RestartSec=10
[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload && sudo systemctl enable --now piped && sudo systemctl restart piped
echo "piped id: $(cat piped-id)"
