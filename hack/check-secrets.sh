#!/usr/bin/env bash
# check-secrets.sh — pre-commit 敏感信息检查（防止私钥/凭据误入库）
#
# 背景：d326946 曾清理过一次误提交的 proxy 二进制与 TLS 证书，之后再次复发
# （hack/build/proxy-main/certs/*.key 进入暂存区）。本脚本在提交前扫描
# 「已暂存（staged）」的变更内容，命中以下任一规则即阻止提交：
#
#   内容规则（逐行匹配新增行）：
#     - PEM 私钥头（-----BEGIN ... PRIVATE KEY-----）
#     - 常见 token 前缀：OpenAI/Anthropic sk-、AWS AKIA、Stripe *_live_、
#       GitHub ghp_/github_pat_、Slack xox*、Google AIza
#     - Bearer 长 token、助记词短语（>=6 词）、敏感变量赋值
#       （*PASSWORD*/ *SECRET*/ *API_KEY*/ *TOKEN* 等 = 字面量长值）
#   文件名规则：*.key / *.p12 / *.pfx / *.keystore / *.jks、id_rsa 等 SSH 私钥、
#     .env（*.example 除外）
#   二进制规则：新暂存的 ELF 可执行文件（构建产物不入库，同 d326946 精神）
#
# 用法：
#   hack/check-secrets.sh            # 检查当前暂存区（pre-commit 钩子调用）
#   hack/check-secrets.sh --install  # 安装钩子：git config core.hooksPath hack/git-hooks
#
# 误报处理：把路径加入下方 ALLOWLIST；紧急绕过用 git commit --no-verify（慎用，
# 绕过前人工确认 diff 里没有密钥）。

set -euo pipefail

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

# ── 路径白名单（glob，逗号分隔语义：任一命中即放行该路径的所有规则） ──
ALLOWLIST=(
  "*.example"          # hack/.env.example、agent.env.example 等示例文件
  "*.sample"
)

path_allowed() {
  local p="$1" pat
  for pat in "${ALLOWLIST[@]}"; do
    # shellcheck disable=SC2254
    case "$p" in $pat) return 0 ;; esac
  done
  return 1
}

# ── 内容规则：RE / EX（排除模式，可空）/ DESC 三个平行数组 ──
# 占位符排除集：$VAR 引用、<...>、{{...}}、changeme/your-*/xxx/example 等
PLACEHOLDER_EX='\$\{?[A-Za-z_]|<[^>]*>|\{\{.*\}\}|[Cc]hangeme|[Yy]our[_-]|[Xx]{3,}|placeholder|dummy|[Ee]xample|\.\.\.|word[0-9]'

RULE_RE=(
  '-----BEGIN[^-]*PRIVATE KEY'
  'AKIA[0-9A-Z]{16}'
  'sk-[A-Za-z0-9_-]{20,}|(sk|rk)_live_[A-Za-z0-9]{16,}'
  '(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}'
  'xox[baprs]-[A-Za-z0-9-]{10,}'
  'AIza[0-9A-Za-z_-]{35}'
  '[Bb]earer[[:space:]]+[A-Za-z0-9._~+/=-]{20,}'
  '(MNEMONIC|SEED_PHRASE|SEED_WORDS)[A-Z_]*[[:space:]]*=[[:space:]]*["'"'"']?[A-Za-z]{2,}([[:space:]]+[A-Za-z]{2,}){5,}'
  '[A-Za-z0-9_.-]*(MNEMONIC|SECRET|PASSWD|PASSWORD|API_?KEY|PRIVATE_?KEY|ACCESS_?TOKEN|AUTH_?TOKEN)[A-Za-z0-9_.-]*[[:space:]]*=[[:space:]]*["'"'"']?[A-Za-z0-9+/=_.-]{12,}'
)
# 规则 1 排除文档式提及：真实 PEM 私钥头是固定串（BEGIN PRIVATE KEY 等），
# 不会含 "..." 或 <占位>；带省略号/尖括号的必是注释或文档示例，避免脚本自捕。
RULE_EX=(
  '\.\.\.|<[^>]*>'
  ''
  ''
  ''
  ''
  ''
  ''
  "$PLACEHOLDER_EX"
  "$PLACEHOLDER_EX"
)
RULE_DESC=(
  "PEM 私钥内容"
  "AWS Access Key ID"
  "OpenAI/Anthropic/Stripe 风格密钥"
  "GitHub token"
  "Slack token"
  "Google API key"
  "Bearer 长 token"
  "助记词短语赋值"
  "敏感变量明文赋值"
)

# ── 安装 git 钩子 ──
if [[ "${1:-}" == "--install" ]]; then
  git config core.hooksPath hack/git-hooks
  echo "✓ 已安装 pre-commit 钩子（core.hooksPath=hack/git-hooks）"
  echo "  卸载：git config --unset core.hooksPath"
  exit 0
fi

VIOLATIONS=()
report() { VIOLATIONS+=("$1"); }

# ── 基线：有 HEAD 用 HEAD，空仓库用空树 ──
BASELINE="$(git rev-parse -q --verify HEAD || true)"
if [[ -z "$BASELINE" ]]; then
  BASELINE="$(git hash-object -t tree /dev/null)"
fi

# ── 1. 内容规则：提取暂存 diff 的新增行（file:line:content）逐条匹配 ──
ADDED="$(git diff --cached -U0 --no-color --no-ext-diff "$BASELINE" | awk '
  /^\+\+\+/ { f=substr($0,5); sub(/\t.*/,"",f); sub(/^b\//,"",f); next }
  /^@@/     { s=$0; sub(/^[^+]*\+/,"",s); sub(/[,].*/,"",s); ln=s-1; next }
  /^\+/     { ln++; print f ":" ln ":" substr($0,2) }
')"

if [[ -n "$ADDED" ]]; then
  for i in "${!RULE_RE[@]}"; do
    matches="$(printf '%s\n' "$ADDED" | grep -E -- "${RULE_RE[$i]}" || true)"
    [[ -z "$matches" ]] && continue
    if [[ -n "${RULE_EX[$i]}" ]]; then
      matches="$(printf '%s\n' "$matches" | grep -Ev -- "${RULE_EX[$i]}" || true)"
      [[ -z "$matches" ]] && continue
    fi
    while IFS= read -r line; do
      f="${line%%:*}"
      path_allowed "$f" && continue
      report "内容  ${line:0:180}  ← ${RULE_DESC[$i]}"
    done <<< "$matches"
  done
fi

# ── 2. 文件名规则 + 3. ELF 二进制检查 ──
STAGED_COUNT=0
mapfile -d '' STAGED < <(git diff --cached --name-only -z --diff-filter=ACMRT "$BASELINE") || true
STAGED_COUNT=${#STAGED[@]}
for ((s=0; s<STAGED_COUNT; s++)); do
  f="${STAGED[$s]}"
  path_allowed "$f" && continue
  base="$(basename "$f")"
  case "$f" in
    *.key|*.p12|*.pfx|*.keystore|*.jks)
      report "文件名 $f  ← 私钥/密钥库文件" ;;
  esac
  case "$base" in
    .env|.env.*)
      report "文件名 $f  ← 环境变量文件（示例请用 *.example）" ;;
    id_rsa|id_dsa|id_ecdsa|id_ed25519)
      report "文件名 $f  ← SSH 私钥" ;;
  esac
  magic="$({ git cat-file blob ":$f" 2>/dev/null || true; } | head -c 4 | od -An -tx1 | tr -d ' \n' || true)"
  if [[ "$magic" == "7f454c46" ]]; then
    report "二进制 $f  ← ELF 可执行文件（构建产物不入库，参见 d326946）"
  fi
done

# ── 汇总 ──
if [[ ${#VIOLATIONS[@]} -eq 0 ]]; then
  echo "✓ check-secrets: 暂存内容未发现敏感信息"
  exit 0
fi

echo "✗ check-secrets: 在暂存内容中发现 ${#VIOLATIONS[@]} 处疑似敏感信息，提交已被阻止：" >&2
for v in "${VIOLATIONS[@]}"; do
  echo "  $v" >&2
done
cat >&2 <<'EOF'

处理建议：
  - 确属密钥/构建产物 → git reset -- <路径> 取消暂存，并补充 .gitignore；
  - 属误报（示例/文档）→ 把路径加入 hack/check-secrets.sh 顶部 ALLOWLIST；
  - 紧急绕过 → git commit --no-verify（先人工确认 diff 中无密钥）。
EOF
exit 1