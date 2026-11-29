# Vendored C++ dependencies

The synthesis harness embeds these files in the Go binary and materializes them
into each writer/build workspace. Compiled specs are standalone executables;
judged validation and generation never download dependencies.

## testlib

- Version: **0.9.52** (`VERSION` in `testlib.h`)
- Upstream: https://github.com/MikeMirzayanov/testlib/
- Source supplied with this task: `/home/olowo/claude-code-fix-me/avito/CodeContests-O/testlib.h`
- SHA-256: `70683174e7e4d99a5ee46d47aa4fa2d12fc85631443181a12a2e5023152397f0`
- License: testlib's permissive license and copyright notices are preserved in
  the header itself.

## jngen

- Library version macro: **0.1** (`JNGEN_VERSION` in `jngen.h`)
- Official upstream: https://github.com/ifsmirnov/jngen
- Pinned commit: `8d1e33be29d6c38d7e0777c54fc380d5084e6105` (2022-11-21,
  `Merge pull request #9 from HNO234/master`; upstream had no tags at this pin)
- File: the upstream single-header `jngen.h`, unmodified
- SHA-256: `0b2e9a93a3239bf60939439ff6bb061ecb99690208d3ccb4a640041fe1c72175`
- License: MIT, copyright Ivan Smirnov; preserved in `jngen.LICENSE` and in
  the header. License SHA-256:
  `8f8965887b969169c6ae83a5a541dc73de60e40b339eb68e6739e60a8edf1c78`

testlib and jngen intentionally live in separate translation units: both
export some identical global names (`rnd`, `registerGen`, `shuffle`). The task
includes only `io.hpp`; harness-owned validator and generator implementations
include testlib and jngen respectively.
