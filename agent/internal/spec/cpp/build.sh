#!/bin/sh
set -eu
src=${1:-spec.cpp}
out=${2:-spec.bin}
exec g++ -std=c++17 -O2 -pipe -I. main.cpp validator.cpp generator.cpp "$src" -o "$out"
