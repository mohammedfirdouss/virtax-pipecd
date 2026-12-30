#!/bin/sh
# Releases a PayLane version through PipeCD: sets the image tag in the app
# config and pushes the commit, and piped starts a deployment. Run on the host
# set up by scripts/pipecd/pipecd-up.sh, then watch it in the PipeCD UI.
#
#   demo/release.sh v2.1           # tags: v1 v2 v2.1 v2.2 v2.3 v2.4 v2.5
#   demo/release.sh v2 "try v2"    # optional commit message
set -eu
TAG=${1:?usage: demo/release.sh TAG [MESSAGE]}
APP=${APP_DIR:-$HOME/apps}/paylane/app.pipecd.yaml
case $TAG in v1 | v2 | v2.1 | v2.2 | v2.3 | v2.4 | v2.5) ;; *) echo "unknown tag $TAG (v1 v2 v2.1 v2.2 v2.3 v2.4 v2.5)" >&2; exit 1 ;; esac
sed -i "s#\(image: .*/paylane:\).*#\1$TAG#" "$APP"
cd "$(dirname "$APP")/.."
git add -A
if git diff --cached --quiet; then echo "paylane is already at $TAG in the app config; nothing to release." >&2; exit 1; fi
git -c user.name=pipecd -c user.email=pipecd@localhost commit -qm "${2:-paylane $TAG}"
git push -q origin main
echo "Pushed paylane $TAG. piped picks it up within a minute; watch Deployments in the PipeCD UI."
