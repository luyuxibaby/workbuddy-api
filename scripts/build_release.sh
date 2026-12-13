#!/usr/bin/env bash
# 构建发布用二进制。
#
# ## 为什么必须有这个脚本
#
# 发布用的构建与日常 `go build` 有两处**不可省略**的差异，漏掉任一项都会
# 把开发者本机的信息带进公开产物：
#
#   -trimpath   把编译时的绝对源码路径（$GOROOT、C:/Users/xxx/...）从二进制
#               里剥掉。Go 默认会把它们烧进 DWARF 与 panic 栈回溯里 ——
#               不加就是白送一份「你的用户名 + 工具链安装路径」。
#               实测不加时 exe 里有 13 处 C:/Users/Administrator/...。
#
#   -s -w       去符号表与 DWARF。顺带把体积从 14.6MB 压到 10.5MB，
#               对「下载即可用」的场景收益明显。
#
# 之前散落在 4 个 md 里的构建命令都没带这两个 flag，属于典型的
# 「文档写了但没人照做」隐患，故收敛到这一个脚本。
#
# ## 用法
#
#   bash scripts/build_release.sh              # Windows amd64（默认）
#   bash scripts/build_release.sh linux-amd64
#   bash scripts/build_release.sh darwin-arm64
#
# 环境要求：Go 在 PATH 中；build/windows/icon.ico 与
# cmd/workbuddy-api/rsrc_windows_amd64.syso 已生成（见 build/ICON_README.md）。
#
# ## 直接产出到安装目录
#
#   OUT_DIR='D:\Program Files\workbuddy-api' bash scripts/build_release.sh
#
# 产物会**直接落在安装目录**（省掉「构建到 dist/ 再手动复制」）。
# ⚠️ Windows 下**运行中的 exe 被独占锁定**，直接覆盖会报
# "The process cannot access the file because it is being used by another process"。
# 故脚本会先探测目标是否被占用并提示停服务 —— 别等构建到一半才失败。

set -euo pipefail

TARGET="${1:-windows-amd64}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# 输出目录：默认 dist/；用 OUT_DIR 环境变量可**直接产出到安装目录**
# （如 OUT_DIR='D:\Program Files\workbuddy-api'），省掉手动复制。
OUT_DIR="${OUT_DIR:-dist}"

case "$TARGET" in
  windows-amd64)  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ;;
  windows-arm64)  GOOS=windows GOARCH=arm64 CGO_ENABLED=0 ;;
  linux-amd64)    GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 ;;
  linux-arm64)    GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 ;;
  darwin-amd64)   GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 ;;
  darwin-arm64)   GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 ;;
  *) echo "未知目标: $TARGET" >&2; exit 2 ;;
esac

OUT="${OUT_DIR}/workbuddy-api"
case "$GOOS" in windows) OUT="${OUT}.exe" ;; esac

# Windows GUI 子系统：-H windowsgui 让它不弹控制台窗口。
# 只对 Windows 生效；Linux/macOS 用 -s -w 即可。
LDFLAGS="-s -w"
[ "$GOOS" = "windows" ] && LDFLAGS="-s -w -H windowsgui"

echo "构建 $GOOS/$GOARCH → $OUT"
echo "  ldflags: $LDFLAGS  (含 -trimpath，剥除本机绝对路径)"

# 目标被运行中的进程占用时，Windows 会拒绝覆盖 —— 先探测并给出可执行的提示，
# 而不是让 go build 在最后一步才失败（那时已经把依赖编译完了，白等）。
if [ -f "$OUT" ] && ! ( : > "$OUT" ) 2>/dev/null; then
  echo "!! 目标文件被占用（多半是服务正在运行）：$OUT" >&2
  echo "   请先停止 workbuddy-api 再构建，例如：" >&2
  echo "     taskkill //F //IM workbuddy-api.exe" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"
GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED="$CGO_ENABLED" \
  go build -trimpath -ldflags "$LDFLAGS" -o "$OUT" ./cmd/workbuddy-api

SIZE=$(wc -c < "$OUT")
echo "完成: $OUT ($((SIZE / 1024 / 1024)) MB)"

# ── 发布前自检 ──────────────────────────────────────────────────
# 只在 Windows 产物上做（其余平台无 .rsrc 可查，但路径检查通用）。
fail=0
if grep -qa "C:/Users/" "$OUT"; then
  echo "!! 产物含本机绝对路径 C:/Users/... —— 检查是否漏了 -trimpath" >&2
  fail=1
fi
if grep -qaE "ghp_|gho_|github_pat_" "$OUT"; then
  echo "!! 产物含 GitHub token" >&2
  fail=1
fi
if [ "$fail" -ne 0 ]; then
  echo "自检未通过，不要发布。" >&2
  exit 1
fi
echo "自检通过：无本机路径、无 token。"