#!/bin/sh
set -eu
src=${1:-spec.cpp}
out=${2:-spec.bin}
# -w: the vendored jngen/testlib headers emit deprecation warnings on every
# compile; the model wastes turns reading them. Spec errors are still errors.
# HACK_CXX: the same compiler the Go harness uses (set by the workspace).
exec "${HACK_CXX:-g++}" -std=c++17 -O2 -pipe -w -Wno-psabi -I. main.cpp validator.cpp generator.cpp "$src" -o "$out"
