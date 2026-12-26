#!/bin/sh
# Turns HTTPS on when a certificate is mounted. HTTP stays, unless FJORD_HTTPS_ONLY is true: then it only leads to
# HTTPS on the standard port. The image's entrypoint runs this before nginx.
set -eu

if [ ! -f /etc/nginx/tls/tls.crt ]; then
    if [ "${FJORD_HTTPS_ONLY:-false}" = true ]; then
        echo "FJORD_HTTPS_ONLY is on, but there is no certificate in /etc/nginx/tls" >&2
        exit 1
    fi
    exit 0
fi
cp /etc/nginx/fjord/tls.conf /etc/nginx/conf.d/tls.conf
if [ "${FJORD_HTTPS_ONLY:-false}" = true ]; then
    sed -i 's|include /etc/nginx/fjord/console.conf;|return 308 https://$host$request_uri;|' /etc/nginx/conf.d/default.conf
fi
