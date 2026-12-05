#!/usr/bin/env bash
# Translate a libpq connection URL, with its credentials already removed, into
# the JDBC URL that Flyway's pgjdbc driver reads.
#
# pgjdbc names several parameters differently from libpq and silently ignores
# names it does not know, so passing the libpq query string through unchanged
# would drop settings such as channel_binding without any error. Parameters
# without a translation are refused instead.
#
# Source this file: it only defines jdbc_url_from_libpq. The deploy pipeline's
# Flyway action carries the same translation, so change both together.

# Usage: jdbc_url_from_libpq "postgresql://host/db?sslmode=verify-full&..."
# Prints the JDBC URL; on an untranslatable URL prints the reason to stderr
# (parameter names only, never values) and returns 1.
jdbc_url_from_libpq() {
  local url=$1 base pair key value joined=""
  local -a pairs=() params=()

  if [[ "$url" != postgresql://* ]]; then
    echo "connection string must start with postgresql://" >&2
    return 1
  fi
  base=${url%%\?*}
  if [[ "$url" == *\?* ]]; then
    IFS='&' read -r -a pairs <<<"${url#*\?}"
  fi

  # ${array[@]+...} keeps bash 3.2 (macOS) from treating an empty array as unset.
  for pair in ${pairs[@]+"${pairs[@]}"}; do
    [[ -z "$pair" ]] && continue
    key=${pair%%=*}
    if [[ "$pair" != *=* ]]; then
      echo "connection parameter has no value: ${key}" >&2
      return 1
    fi
    value=${pair#*=}
    case "$key" in
      sslmode) params+=("sslmode=${value}") ;;
      sslrootcert)
        if [[ "$value" == system ]]; then
          # libpq's "system" means the platform's trusted CAs. pgjdbc reads
          # sslrootcert only as a file path, so use the JVM's trust store instead.
          params+=("sslfactory=org.postgresql.ssl.DefaultJavaSSLFactory")
        else
          params+=("sslrootcert=${value}")
        fi
        ;;
      channel_binding) params+=("channelBinding=${value}") ;;
      application_name) params+=("ApplicationName=${value}") ;;
      *)
        echo "connection parameter has no pgjdbc translation: ${key}" >&2
        return 1
        ;;
    esac
  done

  if [[ ${#params[@]} -gt 0 ]]; then
    joined=$(
      IFS='&'
      echo "${params[*]}"
    )
  fi
  printf 'jdbc:%s%s\n' "$base" "${joined:+?$joined}"
}
