#!/bin/sh
set -eu

VERSION=v0.9.18
REVISION=b21673de41c06096d9eed6e19c144e6b31c26028
DEST="third_party/youtube-tv-core"

if [ ! -d "$DEST/.git" ]; then
  git clone --depth 1 --branch "$VERSION" https://github.com/Cufee/youtube-tv-core.git "$DEST"
fi
if [ "$(git -C "$DEST" rev-parse HEAD)" != "$REVISION" ]; then
  echo "Expected $VERSION in $DEST" >&2
  exit 1
fi

export RUSTFLAGS="-C embed-bitcode=no${RUSTFLAGS:+ $RUSTFLAGS}"

if command -v mise >/dev/null 2>&1; then
  mise x rust@1.91.1 -- cargo build --locked --release --manifest-path "$DEST/core/Cargo.toml"
else
  cargo build --locked --release --manifest-path "$DEST/core/Cargo.toml"
fi

if [ "$(uname)" = "Darwin" ]; then
  clang -dynamiclib -Wl,-all_load -Wl,-install_name,@rpath/libyoutube_tv_core.dylib \
    -o "$DEST/core/target/release/libyoutube_tv_core.dylib" \
    "$DEST/core/target/release/libyoutube_tv_core.a" \
    -framework Security -framework CoreFoundation
fi
