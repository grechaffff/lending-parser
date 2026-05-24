#!/usr/bin/env bash
# Скрипт-помощник: показывает, как переопределить config через env-переменные
# без правки YAML.
set -euo pipefail
export LENDING_PARSER_CHAIN__RPC_URL="${RPC_URL:-https://eth.llamarpc.com}"
export LENDING_PARSER_STORAGE__DRIVER="memory"
export LENDING_PARSER_LOG__LEVEL="debug"
exec ./bin/parser -config ./config.yaml
