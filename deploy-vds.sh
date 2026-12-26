#!/usr/bin/env bash
set -euo pipefail

revision=${1:?Commit SHA required}
[[ "$revision" =~ ^[0-9a-f]{40}$ ]]
exec 9>"$(dirname -- "${BASH_SOURCE[0]}")/.my-utils-api-deploy.lock"
flock -n 9 || { echo "Another API deployment is active" >&2; exit 1; }
container=myutils-api-vds
previous="$container-before-deploy"
image="$container:$revision"
runtime_env=/srv/my-utils-vds/runtime/api.env
gmail_options=()
gmail_home=/srv/my-utils-vds/runtime/business-gmail
if [[ -x /usr/local/bin/gwscli && -d "$gmail_home" ]]; then
  gmail_options=(--env BUSINESS_GMAIL_DRAFTS=1
    --mount type=bind,src=/usr/local/bin/gwscli,dst=/usr/local/bin/gwscli,readonly
    --mount "type=bind,src=$gmail_home,dst=/var/lib/business-gmail")
fi
revision_label='{{with index .Config.Labels "org.opencontainers.image.revision"}}{{.}}{{end}}'
container_identity="{{.Image}} $revision_label"

if [[ ! -r "$runtime_env" || ! -s "$runtime_env" ]]; then
  echo "Missing or unreadable API environment file: $runtime_env" >&2
  exit 1
fi
if docker container inspect "$previous" >/dev/null 2>&1; then
  echo "Resolve the previous API deployment before retrying" >&2
  exit 1
fi
test "$(docker port "$container" 8080/tcp)" = 127.0.0.1:18080
test "$(docker container inspect -f '{{with index .NetworkSettings.Networks "my-utils-vds"}}{{.IPAddress}}{{end}}' "$container")" = 172.29.50.10

release=$(docker image inspect -f "{{.Id}} {{.Os}}/{{.Architecture}} $revision_label" "$image")
read -r image_id image_platform image_revision <<< "$release"
if [[ ! "$image_id" =~ ^sha256:[0-9a-f]{64}$ || "$image_platform" != linux/amd64 || "$image_revision" != "$revision" ]]; then
  echo "Expected a preloaded Linux/amd64 image $image with revision $revision" >&2
  exit 1
fi

previous_identity=$(docker container inspect -f "{{.Id}} $container_identity" "$container")
read -r previous_id previous_image_id previous_revision <<< "$previous_identity"
test -n "$previous_id"
[[ "$previous_revision" =~ ^[0-9a-f]{40}$ ]]
previous_image_revision=$(docker image inspect -f "$revision_label" "$previous_image_id")
if [[ -z "$previous_image_revision" ]]; then
  # Older images stored the revision on the container and used its revision tag at launch.
  test "$(docker container inspect -f '{{.Config.Image}}' "$container")" = "$container:$previous_revision"
else
  test "$previous_image_revision" = "$previous_revision"
fi

wait_healthy() {
  local name="$1" expected_identity="$2" attempt state
  if [[ "$(docker container inspect -f "$container_identity" "$name")" != "$expected_identity" ]]; then
    echo "Unexpected API image or revision on $name" >&2
    return 1
  fi
  for ((attempt=0; attempt<90; attempt++)); do
    state=$(docker container inspect -f '{{.State.Status}} {{with .State.Health}}{{.Status}}{{end}} {{.HostConfig.RestartPolicy.Name}}' "$name")
    if [[ "$state" == 'running healthy unless-stopped' ]]; then
      return 0
    fi
    sleep 2
  done
  docker container inspect -f 'state={{.State.Status}} health={{with .State.Health}}{{.Status}}{{end}} restarts={{.RestartCount}}' "$name" >&2
  return 1
}

rollback() {
  local status=$?
  trap - EXIT
  if [[ "$status" != 0 ]] && docker container inspect "$previous" >/dev/null 2>&1; then
    if [[ "$(docker container inspect -f "{{.Id}} $container_identity" "$previous")" != "$previous_identity" ]]; then
      echo "Previous API container identity changed; investigate before restoring it" >&2
      exit "$status"
    fi
    echo "API deployment failed; attempting to restore the previous container" >&2
    if docker container inspect "$container" >/dev/null 2>&1; then
      docker rm -f "$container" >/dev/null || exit "$status"
    fi
    if docker rename "$previous" "$container" && docker start "$container" >/dev/null \
      && wait_healthy "$container" "$previous_image_id $previous_revision"; then
      echo "Previous API container is healthy again" >&2
    else
      echo "Previous API could not be verified; inspect production and database compatibility" >&2
    fi
  fi
  exit "$status"
}
trap 'exit 130' INT
trap 'exit 143' TERM

docker rename "$container" "$previous"
trap rollback EXIT
docker stop --time 30 "$previous" >/dev/null
docker run --detach --pull=never --restart=unless-stopped --stop-timeout 30 --network my-utils-vds --ip 172.29.50.10 \
  --name "$container" --publish 127.0.0.1:18080:8080 --add-host host.docker.internal:172.29.50.1 \
  --env-file "$runtime_env" --mount type=bind,src=/srv/rcnet-vds/auth,dst=/run/rcnet,readonly \
  --volume /var/lib/rcnet-topology:/run/rcnet-topology:ro \
  "${gmail_options[@]}" \
  --label logging=promtail --label app=my-utils-api \
  --cap-drop=ALL --security-opt=no-new-privileges "$image_id"
wait_healthy "$container" "$image_id $revision"
trap - EXIT
docker rm "$previous" >/dev/null
echo "My Utils API healthy on VDS at $revision"
