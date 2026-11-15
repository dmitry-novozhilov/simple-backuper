#!/bin/sh
# Runs the S3 tests of this module against real servers: Garage and RustFS,
# pinned releases downloaded once into a cache directory and checked by
# SHA-256. Each server runs for the duration of its tests on a loopback
# port with a fresh data directory and is stopped afterwards.
#
#   scripts/test-s3.sh            both
#   scripts/test-s3.sh garage     one of them
#
# SB_TEST_CACHE: the cache directory, ${XDG_CACHE_HOME:-~/.cache}/simple-backuper-test by default.
# SB_TEST_GARAGE_PORT, SB_TEST_RUSTFS_PORT: the ports, 13900 (and the next three) and 19100.
# GOTESTFLAGS: extra flags for go test, such as -v.
set -eu

GARAGE_VERSION=v2.5.0
GARAGE_SHA256=2ff667286217cd73ebcb1c03af993822365000441dfe31a80cb64c5189a9dea8
RUSTFS_VERSION=1.0.5
RUSTFS_SHA256=3d9d42bb4cb7a1589266090d4f9f8238465506cdd9d5e897193377dd6f610aac

cache=${SB_TEST_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/simple-backuper-test}
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
pids=""
cleanup() {
	for p in $pids; do kill "$p" 2>/dev/null || true; done
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

if [ "$(uname -s)-$(uname -m)" != "Linux-x86_64" ]; then
	echo "test-s3: binaries are pinned for Linux x86_64 only, this is $(uname -s)-$(uname -m)" >&2
	exit 1
fi

# fetch URL FILE SHA256: downloads once and checks the sum every time.
fetch() {
	if [ ! -f "$2" ]; then
		echo "downloading $1"
		mkdir -p "$(dirname "$2")"
		curl -fsSL --max-time 600 -o "$2.part" "$1"
		mv "$2.part" "$2"
	fi
	if ! echo "$3  $2" | sha256sum -c --quiet; then
		echo "test-s3: the checksum of $2 is not $3; delete the file to download it again" >&2
		exit 1
	fi
}

# wait_port PORT: waits for a server to answer on it.
wait_port() {
	i=0
	while ! curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$1/"; do
		i=$((i + 1))
		if [ "$i" -ge 60 ]; then
			echo "test-s3: nothing answers on port $1" >&2
			return 1
		fi
		sleep 1
	done
}

# run_tests NAME ENDPOINT REGION ACCESS SECRET: the storage tests, then
# the commands end to end. The storage test creates the bucket.
run_tests() {
	export SB_TEST_S3_ENDPOINT="$2" SB_TEST_S3_REGION="$3" SB_TEST_S3_ACCESS="$4" SB_TEST_S3_SECRET="$5"
	export SB_TEST_S3_BUCKET=test SB_TEST_S3_INSECURE=1 SB_TEST_S3_MAKE_BUCKET=1
	echo "== $1: storage"
	(cd "$root" && go test ./storage -run TestS3Env -count=1 ${GOTESTFLAGS:-})
	echo "== $1: backup, restore, check, replicate"
	(cd "$root" && go test ./app -run TestS3Env -count=1 ${GOTESTFLAGS:-})
}

garage() {
	bin=$cache/garage-$GARAGE_VERSION
	fetch "https://garagehq.deuxfleurs.fr/_releases/$GARAGE_VERSION/x86_64-unknown-linux-musl/garage" "$bin" "$GARAGE_SHA256"
	chmod +x "$bin"
	d=$work/garage
	mkdir -p "$d/meta" "$d/data"
	port=${SB_TEST_GARAGE_PORT:-13900}
	cat > "$d/garage.toml" <<EOT
metadata_dir = "$d/meta"
data_dir = "$d/data"
db_engine = "sqlite"
replication_factor = 1
rpc_bind_addr = "127.0.0.1:$((port + 1))"
rpc_public_addr = "127.0.0.1:$((port + 1))"
rpc_secret = "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"

[s3_api]
s3_region = "garage"
api_bind_addr = "127.0.0.1:$port"
root_domain = ".s3.garage.localhost"

[admin]
api_bind_addr = "127.0.0.1:$((port + 3))"
admin_token = "$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
metrics_token = "$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
EOT
	"$bin" -c "$d/garage.toml" server > "$d/server.log" 2>&1 &
	pid=$!
	pids="$pids $pid"
	wait_port "$port"
	g() { "$bin" -c "$d/garage.toml" "$@"; }
	node=$(g status | grep -E '^[0-9a-f]{16}' | awk '{print $1}' | head -1)
	g layout assign -z dc1 -c 1G "$node" > /dev/null
	g layout apply --version 1 > /dev/null
	g bucket create test > /dev/null
	g key create k > "$d/key.txt"
	g bucket allow --read --write --owner test --key k > /dev/null
	run_tests garage "127.0.0.1:$port" garage "$(awk '/Key ID/ {print $NF}' "$d/key.txt")" "$(awk '/Secret key/ {print $NF}' "$d/key.txt")"
	kill "$pid"
	wait "$pid" 2>/dev/null || true
}

rustfs() {
	zip=$cache/rustfs-$RUSTFS_VERSION.zip
	bin=$cache/rustfs-$RUSTFS_VERSION
	fetch "https://github.com/rustfs/rustfs/releases/download/$RUSTFS_VERSION/rustfs-linux-x86_64-musl-v$RUSTFS_VERSION.zip" "$zip" "$RUSTFS_SHA256"
	if [ ! -x "$bin" ]; then
		unzip -p "$zip" rustfs > "$bin.part"
		chmod +x "$bin.part"
		mv "$bin.part" "$bin"
	fi
	d=$work/rustfs
	mkdir -p "$d/data"
	port=${SB_TEST_RUSTFS_PORT:-19100}
	RUSTFS_ACCESS_KEY=key RUSTFS_SECRET_KEY=secret-key "$bin" server --address "127.0.0.1:$port" --region us-east-1 "$d/data" > "$d/server.log" 2>&1 &
	pid=$!
	pids="$pids $pid"
	wait_port "$port"
	run_tests rustfs "127.0.0.1:$port" us-east-1 key secret-key
	kill "$pid"
	wait "$pid" 2>/dev/null || true
}

case "${1:-all}" in
garage) garage ;;
rustfs) rustfs ;;
all)
	garage
	rustfs
	;;
*)
	echo "usage: $0 [garage|rustfs]" >&2
	exit 2
	;;
esac
echo "test-s3: passed"
