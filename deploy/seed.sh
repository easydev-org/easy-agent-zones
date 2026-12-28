#!/bin/sh
# First-boot seed: copy the image's Ubuntu userland and apt state to the PVC so
# packages installed by any zone survive pod restarts. Existing PVC data wins.
set -e
P=/mnt/ubuntu
mkdir -p "$P"

copy_dir() {
  src="$1"; rel="$2"
  dst="$P/$rel"
  mkdir -p "$dst"
  if [ -d "$src" ] && [ -z "$(ls -A "$dst" 2>/dev/null)" ]; then
    echo "[seed] copying $src -> $dst"
    cp -a "$src/." "$dst/"
  else
    echo "[seed] keep existing $dst"
  fi
}

# The whole /usr is mounted from the PVC in the main container, so copy it
# wholesale on first boot (entrypoint and wrappers live under /opt/zones).
copy_dir "/usr" "usr"
# Restore real apt/dpkg binaries in the PVC copy (a previous seed may have
# overwritten them with the zone wrappers; wrappers now live only in
# /opt/zones/bin and shadow /usr/bin via PATH).
for tool in apt-get apt apt-cache dpkg dpkg-deb dpkg-query; do
  if [ -x "/usr/bin/$tool" ]; then
    cp -a "/usr/bin/$tool" "$P/usr/bin/$tool"
  fi
done
for rel in var/lib/dpkg var/lib/apt var/cache/apt etc/apt etc/alternatives etc/ssl; do
  copy_dir "/$rel" "$rel"
done

mkdir -p "$P/root" "$P/service/keepalive" "$P/root/bin" "$P/home"
if [ ! -f "$P/service/keepalive/run" ]; then
  printf '#!/bin/sh\nexec sleep infinity\n' > "$P/service/keepalive/run"
  chmod +x "$P/service/keepalive/run"
fi

# Ubuntu 26.04 默认软件源（首次写入；已有配置保留）
if [ ! -f "$P/etc/apt/sources.list.d/ubuntu.sources" ]; then
  mkdir -p "$P/etc/apt/sources.list.d"
  cat > "$P/etc/apt/sources.list.d/ubuntu.sources" <<'SRC'
Types: deb
URIs: http://archive.ubuntu.com/ubuntu
Suites: resolute resolute-updates resolute-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
SRC
fi
