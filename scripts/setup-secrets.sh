#!/usr/bin/env bash
set -euo pipefail

MODE="standalone"
TARGET_FILE="${HOME}/.config/agent-feishu-hub/secrets.env"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

usage() {
  cat <<'EOF'
用法: setup-secrets.sh [--mode standalone|agent|hub] [--file <secrets.env>]

无回显交互录入 agent-feishu-hub 所需凭据，自动生成 0600 权限本地环境文件（绝不在终端打印密钥）。
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)
      MODE="${2:-}"
      shift 2
      ;;
    --file)
      TARGET_FILE="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "未知参数: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "$MODE" in
  standalone|agent|hub) ;;
  *)
    echo "无效 --mode: $MODE (仅支持 standalone | agent | hub)" >&2
    exit 2
    ;;
esac

if [[ "$TARGET_FILE" == "~/"* ]]; then
  TARGET_FILE="${HOME}/${TARGET_FILE#~/}"
elif [[ "$TARGET_FILE" == "~" ]]; then
  TARGET_FILE="${HOME}"
fi

mkdir -p "$(dirname "$TARGET_FILE")"
chmod 700 "$(dirname "$TARGET_FILE")"

# 按 dotenv 格式读取已有字段（如文件不存在则为空）
get_existing() {
  local want_key="$1"
  local file="$2"
  [[ -f "$file" ]] || return 0
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line#$'\xef\xbb\xbf'}"
    local trimmed="${line#"${line%%[![:space:]]*}"}"
    [[ -z "$trimmed" || "$trimmed" == \#* ]] && continue
    if [[ "$trimmed" == export\ * || "$trimmed" == export$'\t'* ]]; then
      trimmed="${trimmed#export}"
      trimmed="${trimmed#"${trimmed%%[![:space:]]*}"}"
    fi
    [[ "$trimmed" != *"="* ]] && continue
    local k="${trimmed%%=*}"
    local v="${trimmed#*=}"
    k="${k#"${k%%[![:space:]]*}"}"
    k="${k%"${k##*[![:space:]]}"}"
    v="${v#"${v%%[![:space:]]*}"}"
    v="${v%"${v##*[![:space:]]}"}"
    if [[ ${#v} -ge 2 ]]; then
      if [[ ( "${v:0:1}" == '"' && "${v: -1}" == '"' ) || ( "${v:0:1}" == "'" && "${v: -1}" == "'" ) ]]; then
        v="${v:1:${#v}-2}"
      fi
    fi
    if [[ "$k" == "$want_key" ]]; then
      printf '%s' "$v"
      return 0
    fi
  done < "$file"
}

is_placeholder() {
  local v="${1:-}"
  local upper
  upper="$(printf '%s' "$v" | tr '[:lower:]' '[:upper:]')"
  [[ -z "$v" || "$upper" == REPLACE_WITH_* ]]
}

mask_value() {
  local v="$1"
  if [[ ${#v} -le 8 ]]; then
    printf '***'
  else
    printf '%s***%s' "${v:0:6}" "${v: -3}"
  fi
}

prompt_plain() {
  local key="$1"
  local label="$2"
  local cur
  cur="$(get_existing "$key" "$TARGET_FILE")"
  local hint="未填写"
  if ! is_placeholder "$cur"; then
    hint="当前: $(mask_value "$cur")，直接回车保留"
  fi
  local input=""
  printf '%s (%s): ' "$label" "$hint" >&2
  IFS= read -r input || true
  if [[ -z "$input" ]]; then
    printf '%s' "$cur"
  else
    printf '%s' "$input"
  fi
}

prompt_secret() {
  local key="$1"
  local label="$2"
  local cur
  cur="$(get_existing "$key" "$TARGET_FILE")"
  local hint="输入时不回显"
  if ! is_placeholder "$cur"; then
    hint="当前已设置[已隐藏]，直接回车保留；或粘贴新值"
  fi
  local input=""
  printf '%s (%s): ' "$label" "$hint" >&2
  stty -echo 2>/dev/null || true
  IFS= read -r input || true
  stty echo 2>/dev/null || true
  printf '\n' >&2
  if [[ -z "$input" ]]; then
    printf '%s' "$cur"
  else
    printf '%s' "$input"
  fi
}

echo "=== agent-feishu-hub 凭据交互录入 (mode=${MODE}) ==="
echo "目标文件: ${TARGET_FILE}"
echo ""

TMP_FILE="${TARGET_FILE}.tmp.$$"
cleanup() {
  rm -f "$TMP_FILE"
}
trap cleanup EXIT

(
  umask 077
  printf '# agent-feishu-hub 本地凭据文件（权限 0600，切勿提交到仓库或发进聊天窗口）\n' > "$TMP_FILE"
  printf '# 生成工具: scripts/setup-secrets.sh (mode=%s)\n\n' "$MODE" >> "$TMP_FILE"

  if [[ "$MODE" == "standalone" || "$MODE" == "hub" ]]; then
    app_id="$(prompt_plain "FEISHU_APP_ID" "飞书 App ID (cli_...)")"
    app_secret="$(prompt_secret "FEISHU_APP_SECRET" "飞书 App Secret")"
    owner_open_id="$(prompt_plain "FEISHU_OWNER_OPEN_ID" "本人飞书 Open ID (ou_...)")"

    [[ -z "$app_id" ]] && app_id="REPLACE_WITH_FEISHU_APP_ID"
    [[ -z "$app_secret" ]] && app_secret="REPLACE_WITH_FEISHU_APP_SECRET"
    [[ -z "$owner_open_id" ]] && owner_open_id="REPLACE_WITH_OWNER_OPEN_ID"

    printf 'FEISHU_APP_ID=%s\n' "$app_id" >> "$TMP_FILE"
    printf 'FEISHU_APP_SECRET=%s\n' "$app_secret" >> "$TMP_FILE"
    printf 'FEISHU_OWNER_OPEN_ID=%s\n' "$owner_open_id" >> "$TMP_FILE"
  fi

  if [[ "$MODE" == "agent" ]]; then
    hub_token="$(prompt_secret "HUB_NODE_TOKEN" "中心 Hub 节点认证口令 (HUB_NODE_TOKEN)")"
    [[ -z "$hub_token" ]] && hub_token="REPLACE_WITH_HUB_NODE_TOKEN"
    printf 'HUB_NODE_TOKEN=%s\n' "$hub_token" >> "$TMP_FILE"
  elif [[ "$MODE" == "hub" ]]; then
    node_token="$(prompt_secret "NODE_A_TOKEN" "节点 workstation-a 口令 (NODE_A_TOKEN)")"
    [[ -z "$node_token" ]] && node_token="REPLACE_WITH_NODE_A_TOKEN"
    printf 'NODE_A_TOKEN=%s\n' "$node_token" >> "$TMP_FILE"
  fi
)

chmod 600 "$TMP_FILE"
mv -f "$TMP_FILE" "$TARGET_FILE"
chmod 600 "$TARGET_FILE"

echo ""
echo "已安全写入凭据文件（权限 0600）: ${TARGET_FILE}"
if [[ -x "${REPO_DIR}/bin/agent-feishu-hub" ]]; then
  CFG_HINT="${HOME}/.config/agent-feishu-hub/desktop.yaml"
  [[ "$MODE" == "agent" ]] && CFG_HINT="${HOME}/.config/agent-feishu-hub/agent.yaml"
  echo "下一步可直接运行校验："
  echo "  ${REPO_DIR}/bin/agent-feishu-hub check  -c ${CFG_HINT}"
  [[ "$MODE" != "agent" ]] && echo "  ${REPO_DIR}/bin/agent-feishu-hub verify -c ${CFG_HINT}"
fi
