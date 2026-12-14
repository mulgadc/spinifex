#!/bin/sh
# The GPU worker image picks the k3s binary of the guest architecture as the
# eks-node image does; the same checks run against its setup.sh.
set -eu
DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SETUP="${DIR}/setup.sh" exec sh "${DIR}/../eks-node/k3s-asset_test.sh"
