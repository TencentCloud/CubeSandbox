#!/bin/sh
set -eu

chart=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)

render() {
  helm template volume-paths "$chart" \
    --set-string mysql.password=test --set-string mysql.rootPassword=test \
    --set-string redis.password=test \
    -s templates/node-operator.yaml -s templates/master.yaml "$@"
}

assert_secret() {
  [ "$(printf '%s\n' "$1" | grep -Fc 'mountPath: /etc/cube/s3-credentials')" = 2 ]
  [ "$(printf '%s\n' "$1" | grep -A1 -F 'mountPath: /etc/cube/s3-credentials' | grep -Fc 'readOnly: true')" = 2 ]
  [ "$(printf '%s\n' "$1" | grep -A1 -F 'secretName: "volume-refs"' | grep -Fc 'defaultMode: 0400')" = 2 ]
}

defaults=$(render)
printf '%s\n' "$defaults" | grep -Fq '"/data/cubelet/state/volume-s3/passwd"'
if printf '%s\n' "$defaults" | grep -Eq 'volume-s3-credentials|CUBE_COS_PASSWD_FILE'; then
  exit 1
fi

configured=$(render --set hostPaths.dataCubelet=/srv/cubelet \
  --set volumeCos.enabled=true --set volumeCos.existingSecret=cos-conf \
  --set volumeS3.credentialsExistingSecret=volume-refs)
for path in state/volume-s3/passwd run/volume-s3 state/volume-cos/.passwd-cosfs run/volume-cos storage/cubestor/local storage/cubestor/share; do
  printf '%s\n' "$configured" | grep -Fq "\"/srv/cubelet/$path\""
done
assert_secret "$configured"

external=$(render --set minio.enabled=false --set cubeCubestor.enabled=false --set controlPlane.artifactStore.s3Backed=false \
  --set volumeS3.existingSecret=s3-conf \
  --set volumeS3.credentialsExistingSecret=volume-refs)
printf '%s\n' "$external" | grep -Fq 'name: CUBE_S3_PASSWD_DIR'
assert_secret "$external"

if output=$(render --set minio.enabled=false --set cubeCubestor.enabled=false --set controlPlane.artifactStore.s3Backed=false \
  --set volumeS3.credentialsExistingSecret=volume-refs 2>&1); then
  printf '%s\n' 'expected credentialsExistingSecret without an S3 backend to fail' >&2
  exit 1
fi
printf '%s\n' "$output" | grep -Fq 'volumeS3.credentialsExistingSecret requires the S3 volume plugin'
