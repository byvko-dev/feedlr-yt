#!/bin/sh
set -eu

VERSION="${YOUTUBE_TV_CORE_VERSION:-v0.7.0}"
DEST="third_party/youtube-tv-core"

if [ ! -d "$DEST/.git" ]; then
  rm -rf "$DEST"
  git clone --depth 1 --branch "$VERSION" https://github.com/Cufee/youtube-tv-core.git "$DEST"
fi

export RUSTFLAGS="-C embed-bitcode=no${RUSTFLAGS:+ $RUSTFLAGS}"

if command -v mise >/dev/null 2>&1; then
  mise x rust@1.91.1 -- cargo build --release --manifest-path "$DEST/core/Cargo.toml"
else
  cargo build --release --manifest-path "$DEST/core/Cargo.toml"
fi

if [ "$(uname)" = "Darwin" ]; then
  clang -dynamiclib -Wl,-all_load -Wl,-install_name,@rpath/libyoutube_tv_core.dylib \
    -o "$DEST/core/target/release/libyoutube_tv_core.dylib" \
    "$DEST/core/target/release/libyoutube_tv_core.a" \
    -framework Security -framework CoreFoundation
fi
