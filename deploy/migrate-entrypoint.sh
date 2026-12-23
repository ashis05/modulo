#!/bin/sh
# Runs goose up. DATABASE_URL has no password when DATABASE_PASSWORD_FILE is
# set; the password is read from that file and never printed.
set -eu

: "${DATABASE_URL:?DATABASE_URL is not set}"

if [ -n "${DATABASE_PASSWORD_FILE:-}" ]; then
  pw="$(tr -d '\r\n' < "$DATABASE_PASSWORD_FILE")"
  [ -n "$pw" ] || { echo "DATABASE_PASSWORD_FILE points at an empty file" >&2; exit 1; }
  # Percent-encode everything but unreserved characters.
  enc="$(printf '%s' "$pw" | od -An -v -tx1 | tr -d ' \n' | sed -E 's/(..)/%\1/g')"
  # Insert as the password: scheme://user[:old]@host... -> scheme://user:enc@host...
  scheme="${DATABASE_URL%%://*}"
  rest="${DATABASE_URL#*://}"
  userinfo="${rest%%@*}"
  hostpart="${rest#*@}"
  user="${userinfo%%:*}"
  DATABASE_URL="$scheme://$user:$enc@$hostpart"
fi

exec goose -dir /migrations postgres "$DATABASE_URL" up
