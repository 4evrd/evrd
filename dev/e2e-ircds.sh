#!/usr/bin/env bash
# evrd against real IRC servers, in Docker:
#
#   dev/e2e-ircds.sh [name…]
#
# Starts each server (all but solanum by default) and runs TestHopRealServers
# (internal/client): mIRC through evrd hops a channel someone else is in,
# ten times, and is back in it each time with both of them in its nicklist
# (#175). The servers:
#
#   ngircd      dev/ngircd (IRCForever's)
#   ergo        ghcr.io/ergochat/ergo:stable (boson.chat's)
#   inspircd    inspircd/inspircd-docker
#   unrealircd  dev/ircds/unrealircd, from unrealircd.org
#   solanum     dev/ircds/solanum, from source (Libera.Chat's; the
#               charybdis/ratbox family)
#   hybrid      dev/ircds/hybrid, from source (OFTC's and EFnet's family)
#
# Each test config turns off what would get in a test's way, not the
# server's behaviour: connection throttles, ident, UnrealIRCd's join flood
# limit, Solanum's split mode.
#
# solanum only by name: in Docker Desktop its authd finds no name servers
# (whatever /etc/resolv.conf says) and restarts, so a client's hostname
# lookup can hang past any timeout. When the lookup gives up (30s) it
# passes.
#
# Needs docker and go.
set -euo pipefail
cd "$(dirname "$0")/.."

all=(ngircd ergo inspircd unrealircd solanum hybrid)
default=(ngircd ergo inspircd unrealircd hybrid)
names=("${@:-${default[@]}}")
port=16680
servers=()
started=()
cleanup() {
	for n in "${started[@]}"; do
		docker rm -f "evrd-e2e-ircd-$n" >/dev/null 2>&1 || true
	done
}
trap cleanup EXIT
for n in "${names[@]}"; do
	opts=()
	case $n in
	ngircd) docker build -q -t evrd-e2e-ngircd dev/ngircd >/dev/null; image=evrd-e2e-ngircd ;;
	ergo) image=ghcr.io/ergochat/ergo:stable ;;
	inspircd) image=inspircd/inspircd-docker:latest ;;
	unrealircd | solanum | hybrid)
		echo "building $n…"
		docker build -q -t "evrd-e2e-$n" "dev/ircds/$n" >/dev/null
		image=evrd-e2e-$n
		;;
	*) echo "no server called $n (${all[*]})" >&2; exit 2 ;;
	esac
	docker rm -f "evrd-e2e-ircd-$n" >/dev/null 2>&1 || true
	docker run -d ${opts[@]+"${opts[@]}"} --name "evrd-e2e-ircd-$n" -p "127.0.0.1:$port:6667" "$image" >/dev/null
	started+=("$n")
	servers+=("$n=127.0.0.1:$port")
	port=$((port + 1))
done
for s in "${servers[@]}"; do
	addr=${s#*=}
	for i in $(seq 1 100); do
		if (exec 3<>"/dev/tcp/${addr%:*}/${addr#*:}") 2>/dev/null; then break; fi
		sleep 0.2
	done
done
sleep 2 # listening isn't quite taking clients yet on some
EVRD_E2E_IRCDS=$(IFS=,; echo "${servers[*]}") go test -count=1 -timeout 30m -run TestHopRealServers -v ./internal/client
