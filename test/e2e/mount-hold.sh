#!/usr/bin/env bash
# Checks mountHoldSeconds on a KinD cluster where `helm test` deployed the LVM demo.
set -euxo pipefail

app=carina-vg-ssd-deploy-demo-test
pvc=carina-vg-ssd-testpvc
selector=app=web-server,storageclass=carina-vg-ssd
configmap=carina-csi-driver-csi-config

k() { kubectl -n carina "$@"; }
driver() { k exec -c csi-carina-node ds/csi-carina-node -- "$@"; }
# Look from the node itself, to also check mount propagation
on_node() { docker exec kind-control-plane "$@"; }
wait_for() {
  for _ in $(seq 90); do
    if "$@"; then return 0; fi
    sleep 2
  done
  return 1
}
start() {
  k scale deploy "$app" --replicas=1
  k rollout status deploy "$app" --timeout=300s
}
stop() {
  k scale deploy "$app" --replicas=0
  k wait --for=delete pod -l "$selector" --timeout=120s
}
held() { on_node findmnt "$hold"; }
not_mounted() { ! on_node grep "$volume" /proc/mounts; }
config_is() { driver grep "\"mountHoldSeconds\": $1" /etc/carina/config.json; }

k rollout status deploy "$app" --timeout=300s
pv=$(k get pvc "$pvc" -o "jsonpath={.spec.volumeName}")
volume="volume-$pv"
hold="/var/lib/kubelet/plugins/carina-mount-hold/$volume/mnt"
k exec "deploy/$app" -- sh -c "echo hello > /var/lib/www/html/data"

echo "Disabled by default: a stopped pod leaves nothing mounted"
stop
wait_for not_mounted
start

echo "Enabled without restarting the driver: the mount outlives the pod"
k get configmap "$configmap" -o yaml | sed 's/"mountHoldSeconds": 0/"mountHoldSeconds": 3600/' | k replace -f -
wait_for config_is 3600
sleep 5
stop
wait_for held

echo "The mount survives a driver restart, and the next pod reuses it"
k rollout restart ds/csi-carina-node
k rollout status ds/csi-carina-node --timeout=120s
held
start
k exec "deploy/$app" -- grep hello /var/lib/www/html/data
if held; then exit 1; fi

echo "Deleting the PVC removes a held volume"
stop
wait_for held
k delete pvc "$pvc"
kubectl wait --for=delete "pv/$pv" --timeout=180s
not_mounted
if driver lvs --noheadings -o lv_name | grep "$volume"; then exit 1; fi
