#!/bin/bash
# Build the gufo-webui single binary.
set -euo pipefail
cd "$(dirname "$0")"
export PATH=/home/maks/build/go-toolchain/bin:$PATH
export GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath
go vet ./...
go build -o gufo-webui .
echo "built $(pwd)/gufo-webui"
