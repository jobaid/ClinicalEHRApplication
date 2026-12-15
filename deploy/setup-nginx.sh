#!/usr/bin/env bash
#
# Puts nginx + a Let's Encrypt certificate in front of the application on a plain Ubuntu server -
# no control panel involved.
#
#   sudo DOMAIN=my.2set.com UPSTREAM=127.0.0.1:8040 EMAIL=you@example.com CLOUDFLARE=1 \
#        bash deploy/setup-nginx.sh
#
#   DOMAIN      the public hostname (default my.2set.com)
#   WWW         an extra name, e.g. www.example.com for an apex domain. Empty by default: a
#               subdomain such as my.2set.com has no www form.
#   UPSTREAM    where the stack's web container is published (WEB_PORT in .env.docker)
#   EMAIL       for Let's Encrypt expiry notices. Without it the certificate step is skipped.
#   CLOUDFLARE  1 if the hostname is proxied through Cloudflare (orange cloud). Restores the real
#               visitor IP from CF-Connecting-IP, trusting that header ONLY from Cloudflare's ranges.
#
# Run it AFTER the stack is up (deploy/setup-server.sh does that). Safe to re-run, and safe on a
# server that already hosts other sites: it writes one site file of its own and touches no other
# site, including nginx's default one.

set -euo pipefail

DOMAIN="${DOMAIN:-my.2set.com}"
WWW="${WWW:-}"
EMAIL="${EMAIL:-}"
UPSTREAM="${UPSTREAM:-127.0.0.1:8040}"
CLOUDFLARE="${CLOUDFLARE:-0}"
SITE_NAME="billing-$DOMAIN"
SITE="/etc/nginx/sites-available/$SITE_NAME"

bold() { printf '\033[1m%s\033[0m\n' "$*"; }
ok()   { printf '  \033[32mok\033[0m   %s\n' "$*"; }
warn() { printf '  \033[33mwarn\033[0m %s\n' "$*"; }
die()  { printf '  \033[31mfail\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run this with sudo."

NAMES="$DOMAIN${WWW:+ $WWW}"

# ---------------------------------------------------------------- 1. the app must be up first
bold "1. Application"
curl -fsS -o /dev/null "http://$UPSTREAM/" 2>/dev/null \
  || die "nothing is answering on http://$UPSTREAM - start the stack first (deploy/setup-server.sh)."
ok "application answering on $UPSTREAM"

# ---------------------------------------------------------------- 2. DNS
#
# Checked before certbot runs, because a Let's Encrypt failure is rate-limited and its error
# message does not say "your DNS is wrong" - it just says the challenge failed.
bold "2. DNS"
MYIP="$(curl -fsS --max-time 10 https://api.ipify.org || echo '')"
for host in $NAMES; do
  RESOLVED="$(getent ahostsv4 "$host" 2>/dev/null | awk 'NR==1{print $1}')"
  if [ -z "$RESOLVED" ]; then
    warn "$host does not resolve yet - certbot will fail for it"
  elif [ "$CLOUDFLARE" = "1" ]; then
    # Behind Cloudflare the name resolves to Cloudflare, never to this server - nothing to compare.
    ok "$host -> $RESOLVED (Cloudflare; make sure its DNS record points at $MYIP)"
  elif [ -n "$MYIP" ] && [ "$RESOLVED" != "$MYIP" ]; then
    warn "$host resolves to $RESOLVED but this server is $MYIP (proxied through Cloudflare? re-run with CLOUDFLARE=1)"
  else
    ok "$host -> $RESOLVED"
  fi
done

# ---------------------------------------------------------------- 3. packages
bold "3. nginx and certbot"
export DEBIAN_FRONTEND=noninteractive
if ! command -v nginx >/dev/null 2>&1 || ! command -v certbot >/dev/null 2>&1 \
   || ! dpkg -s python3-certbot-nginx >/dev/null 2>&1; then
  apt-get update -qq
  apt-get install -y -qq nginx certbot python3-certbot-nginx >/dev/null
fi
ok "installed"

# ---------------------------------------------------------------- 4. Cloudflare real IP (optional)
#
# Behind Cloudflare every request arrives from a Cloudflare address, so audit logs and sign-in
# records would show Cloudflare instead of the visitor. CF-Connecting-IP carries the real one, but
# anyone can send that header, so it is believed only from Cloudflare's published ranges. Scoped to
# this server block: other sites on the machine are unaffected.
REALIP=""
if [ "$CLOUDFLARE" = "1" ]; then
  bold "4. Cloudflare ranges"
  CF4="$(curl -fsS --max-time 15 https://www.cloudflare.com/ips-v4)" || die "could not download Cloudflare's IPv4 ranges"
  CF6="$(curl -fsS --max-time 15 https://www.cloudflare.com/ips-v6)" || die "could not download Cloudflare's IPv6 ranges"
  for net in $CF4 $CF6; do REALIP="$REALIP    set_real_ip_from $net;"$'\n'; done
  REALIP="$REALIP    real_ip_header CF-Connecting-IP;"
  ok "$(echo "$CF4 $CF6" | wc -w) Cloudflare ranges trusted for CF-Connecting-IP"
fi

# ---------------------------------------------------------------- 5. site
#
# Written as plain HTTP only. certbot rewrites this file to add the TLS server block and the
# redirect, copying these proxy settings across - which is why they live in the location block
# rather than anywhere else.
bold "5. Site configuration"
cat > "$SITE" <<NGINX
server {
    listen 80;
    listen [::]:80;
    server_name $NAMES;

    # Uploaded insurance cards and ID documents are posted as base64 JSON, which inflates them by
    # about a third. The 1m default rejects a phone photo.
    client_max_body_size 25m;

    server_tokens off;
    add_header X-Content-Type-Options "nosniff" always;
    add_header X-Frame-Options "DENY" always;
    add_header Referrer-Policy "strict-origin-when-cross-origin" always;

$REALIP

    location / {
        proxy_pass http://$UPSTREAM;
        proxy_http_version 1.1;

        proxy_set_header Host              \$host;
        proxy_set_header X-Real-IP         \$remote_addr;
        proxy_set_header X-Forwarded-For   \$proxy_add_x_forwarded_for;
        # The API marks the trusted-device cookie Secure based on this header. Without it, "trust
        # this device for 30 days" silently stops working behind TLS.
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_set_header Connection        "";

        # GET /api/stream is a Server-Sent Events feed held open for the whole session - it is what
        # replaced Firestore's onSnapshot. nginx buffers proxied responses by default, which holds
        # events back until the buffer fills: the page loads, shows correct data once, and then
        # never updates again. It looks like an application bug rather than a proxy setting.
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 24h;
    }
}
NGINX

ln -sf "$SITE" "/etc/nginx/sites-enabled/$SITE_NAME"
# The default site is deliberately left alone: on a shared server it may be serving something, and
# our explicit server_name wins for $DOMAIN regardless.
nginx -t || die "nginx rejected the configuration (shown above)."
systemctl reload nginx
ok "nginx serving $NAMES on port 80 -> $UPSTREAM"

# ---------------------------------------------------------------- 6. certificate
bold "6. HTTPS"
CERT_ARGS=()
for host in $NAMES; do CERT_ARGS+=(-d "$host"); done
if [ -z "$EMAIL" ]; then
  warn "no EMAIL set - skipping certbot. Run it yourself when DNS is ready:"
  echo "    certbot --nginx ${CERT_ARGS[*]} --agree-tos -m you@example.com --redirect"
else
  # --redirect adds the 80 -> 443 redirect. This application carries PHI; plain HTTP would put
  # patient names, dates of birth and SSNs on the wire in clear text.
  certbot --nginx "${CERT_ARGS[@]}" --agree-tos -m "$EMAIL" --redirect --keep-until-expiring -n \
    || die "certbot failed - almost always DNS, or Cloudflare forcing HTTPS during the challenge. See deploy/SERVER-2SET.md."
  ok "certificate issued and HTTP redirects to HTTPS"
  systemctl reload nginx
fi

# ---------------------------------------------------------------- 7. firewall
bold "7. Firewall"
if command -v ufw >/dev/null 2>&1; then
  ufw allow 22/tcp  >/dev/null 2>&1 || true
  ufw allow 80/tcp  >/dev/null 2>&1 || true
  ufw allow 443/tcp >/dev/null 2>&1 || true
  ok "ufw: 22, 80, 443 allowed (the app's own ports deliberately NOT opened - they are loopback-bound)"
  warn "ufw is not enabled by this script. Enable it yourself with: ufw enable"
else
  warn "ufw not installed - make sure your cloud firewall allows 80 and 443, and NOT the app's ports"
fi

bold "Done."
echo
echo "  Open https://$DOMAIN"
echo "  Every account is taken through authenticator enrolment on first sign-in (MFA_ENFORCEMENT=all)."
echo
echo "  Check the live feed works: open the app in two tabs, post a payment in one,"
echo "  and it should appear in the other without refreshing."
echo
