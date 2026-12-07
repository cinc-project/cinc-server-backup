#!/usr/bin/env bash
# Install and start the Erlang Cinc Server (erchef) on a GitHub Actions
# runner, for the end-to-end jobs. Afterwards:
#   $WORKDIR/pivotal.pem  the superuser's key, readable by the runner user
#   $WORKDIR/ca.pem       the server's self-signed certificate
#   $WORKDIR/certs.pem    the system CA bundle plus ca.pem, for SSL_CERT_FILE
# and the server URL is printed on stdout (https://<fqdn>).
#
# The setup follows cinc-server-ng's differential workflow, which documents
# why each step is needed.
#
# Usage: .github/scripts/install-cinc-server.sh
#   CINC_SERVER_VERSION  version to install, e.g. 15.10.125
#   WORKDIR              where the key and certificates go
set -euo pipefail

: "${CINC_SERVER_VERSION:?set CINC_SERVER_VERSION}"
: "${WORKDIR:?set WORKDIR}"
mkdir -p "$WORKDIR"

curl -fsSL https://omnitruck.cinc.sh/install.sh |
	sudo bash -s -- -P cinc-server -c stable -v "$CINC_SERVER_VERSION" >&2

# Cinc Server reads /etc/cinc-project, not Chef's /etc/opscode. Pin api_fqdn:
# the public API is only routed for requests addressed to it. Read the FQDN
# before the /etc/hosts entry below can make `hostname -f` say "localhost".
fqdn=$(hostname -f)
sudo mkdir -p /etc/cinc-project
printf "api_fqdn '%s'\n" "$fqdn" | sudo tee /etc/cinc-project/cinc-server.rb >&2
sudo cinc-server-ctl reconfigure --chef-license=accept >&2

# Requests on the external interface fall through to nginx's landing page on
# a fresh install (a maintenance-mode allowlist read fails), while loopback
# requests reach erchef. The certificate names $fqdn, so TLS still verifies.
echo "127.0.0.1 $fqdn" | sudo tee -a /etc/hosts >&2

# reconfigure returns before erchef serves.
ready() { grep -q '"status":"pong"' <<<"$(curl -fsSk "https://$fqdn/_status" 2>/dev/null)"; }
for _ in $(seq 60); do
	ready && break
	sleep 5
done
if ! ready; then
	echo "Cinc Server never became ready" >&2
	sudo cinc-server-ctl status >&2 || true
	exit 1
fi

sudo cp /etc/cinc-project/pivotal.pem "$WORKDIR/pivotal.pem"
sudo chown "$(id -u):$(id -g)" "$WORKDIR/pivotal.pem"
openssl s_client -showcerts -connect 127.0.0.1:443 -servername "$fqdn" </dev/null 2>/dev/null |
	openssl x509 -outform PEM >"$WORKDIR/ca.pem"
test -s "$WORKDIR/ca.pem"
cat /etc/ssl/certs/ca-certificates.crt "$WORKDIR/ca.pem" >"$WORKDIR/certs.pem"

# An API path answered with HTML means requests aren't reaching erchef.
body=$(curl -sS --cacert "$WORKDIR/ca.pem" -H "X-Chef-Version: 18.10.17" "https://$fqdn/users")
if grep -qi "<!DOCTYPE html>" <<<"$body"; then
	echo "Cinc Server answered an API path with its landing page:" >&2
	head -c 400 <<<"$body" >&2
	exit 1
fi

echo "https://$fqdn"
