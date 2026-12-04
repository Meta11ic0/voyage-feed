#!/bin/sh
# VoyageFeed 环境预检：换机首跑或 S4.6 复验前执行。输出 检查项/结果/建议 三列。
# 只读检查，sudo 只用于读取旧式 iptables 表（第 3 项），不可用时跳过并提示，不自动执行任何修复。
set -u
PASS=0; FAIL=0
ok()   { printf '%-28s %-6s %s\n' "$1" OK "$2"; PASS=$((PASS+1)); }
bad()  { printf '%-28s %-6s %s\n' "$1" FAIL "$2"; FAIL=$((FAIL+1)); }
info() { printf '%-28s %-6s %s\n' "$1" INFO "$2"; }

echo "== VoyageFeed preflight $(date '+%F %T') =="

# 1 工具链
GO=""
for c in go /usr/local/go/bin/go; do command -v "$c" >/dev/null 2>&1 && GO="$c" && break; done
[ -n "$GO" ] && ok "go" "$($GO version 2>/dev/null | cut -d' ' -f3)（$GO）" || bad "go" "未找到；装 Go 1.25 或用 /usr/local/go/bin/go"
docker version --format '{{.Server.Version}}' >/dev/null 2>&1 && ok "docker" "server $(docker version --format '{{.Server.Version}}')" || bad "docker" "Docker Engine 不可用"
docker compose version >/dev/null 2>&1 && ok "compose" "$(docker compose version --short)" || bad "compose" "Compose v2 不可用"

# 2 镜像
for img in postgres:17 golang:1.25.14-bookworm debian:bookworm-slim; do
  docker image inspect "$img" >/dev/null 2>&1 && ok "镜像 $img" 本地存在 || bad "镜像 $img" "缺失；Docker Hub 超时先配镜像加速器再 docker pull"
done

# 3 iptables-legacy 探针。这一项只解释原因，连通与否以第 4 项的「容器间网络」探针为准。
#   先免 sudo 看系统 iptables 的后端：是 legacy 时旧式表就是 Docker 的现行规则，判 OK，不去碰 sudo。
#   否则看旧式表的内容（需要 sudo）：策略 DROP，或任一规则跳到以 DOCKER 开头的链 → FAIL；
#   策略 ACCEPT 且没有规则 → OK；旧式模块未加载或没有 filter 表 → OK；
#   ACCEPT 且只有非 DOCKER 规则、sudo 不可用、命令失败 → INFO。
#   VF_LEGACY_NAMES、VF_IPTABLES、VF_PRIV 只供桩测试替换路径与提权方式。
legacy_names=${VF_LEGACY_NAMES:-/proc/net/ip_tables_names}
iptables_bin=${VF_IPTABLES:-$(command -v iptables 2>/dev/null || echo /usr/sbin/iptables)}
priv="sudo -n"; [ "$(id -u)" = 0 ] && priv=""
priv=${VF_PRIV-$priv}
ver=$("$iptables_bin" --version 2>/dev/null || true)
case "$ver" in
  *"(legacy)"*)
    ok "iptables-legacy" "系统 iptables 是旧式后端，旧式表是现行规则" ;;
  *)
    if [ ! -e "$legacy_names" ]; then
      ok "iptables-legacy" "旧式 iptables 模块未加载，旧式表不存在"
    elif [ -n "$priv" ] && ! $priv true 2>/dev/null; then
      info "iptables-legacy" "旧式模块已加载，sudo 不可用，人工执行：sudo iptables-legacy -S FORWARD；正常时应只有 -P FORWARD ACCEPT 一行，否则见 PLAN 环境坑第 1 条"
    else
      TABLES=$($priv cat "$legacy_names" 2>/dev/null); RC=$?
      if [ "$RC" -ne 0 ]; then
        info "iptables-legacy" "读不到旧式表清单（退出码 $RC），人工执行：sudo iptables-legacy -S FORWARD"
      elif ! printf '%s\n' "$TABLES" | grep -qx filter; then
        ok "iptables-legacy" "旧式 filter 表不存在"
      else
        RULES=$($priv iptables-legacy -S FORWARD 2>&1); RC=$?
        if [ "$RC" -ne 0 ]; then
          info "iptables-legacy" "iptables-legacy -S FORWARD 失败（退出码 $RC）：$(printf '%s' "$RULES" | head -n 1)"
        elif printf '%s\n' "$RULES" | grep -Eq '^-P FORWARD DROP[[:space:]]*$' || printf '%s\n' "$RULES" | grep -Eq '(^|[[:space:]])-[jg][[:space:]]+DOCKER[A-Za-z0-9_-]*([[:space:]]|$)'; then
          bad "iptables-legacy" "系统 iptables 不是旧式后端，旧式 FORWARD 链里却有 DROP 策略或 DOCKER 链，会丢容器间流量（Docker 被单独指定用旧式后端时属误报）：$(printf '%s\n' "$RULES" | grep -E '^-P FORWARD|(^|[[:space:]])-[jg][[:space:]]+DOCKER' | tr '\n' ';')；修复见 PLAN 环境坑第 1 条"
        elif printf '%s\n' "$RULES" | grep -Eq '^-P FORWARD ACCEPT[[:space:]]*$' && ! printf '%s\n' "$RULES" | grep -Eq '^-[AI][[:space:]]'; then
          ok "iptables-legacy" "策略 ACCEPT，FORWARD 链没有规则"
        elif printf '%s\n' "$RULES" | grep -Eq '^-P FORWARD ACCEPT[[:space:]]*$'; then
          info "iptables-legacy" "旧式 FORWARD 链有规则但没有 DOCKER 跳转，人工核对：$(printf '%s\n' "$RULES" | grep -E '^-[AI][[:space:]]' | tr '\n' ';')"
        else
          info "iptables-legacy" "无法识别 iptables-legacy 的输出，人工核对：$(printf '%s' "$RULES" | head -n 3 | tr '\n' ';')"
        fi
      fi
    fi
    # 模块未加载时不可能有残留，这一行只在模块已加载时提示。
    [ -e "$legacy_names" ] && info "iptables-legacy nat" "旧式 nat 表与 IPv6 旧式表的残留不在判法内；2026-12-03 的修复只清了 filter"
esac

# 4 容器网络连通探针（临时网络 + pg_isready）
NET="vf-preflight-$$"
if docker network create "$NET" >/dev/null 2>&1; then
  CID=$(docker run -d --rm --name "vf-pf-pg-$$" --network "$NET" -e POSTGRES_PASSWORD=p -e POSTGRES_DB=t postgres:17 2>/dev/null | cut -c1-12)
  if [ -n "$CID" ]; then
    sleep 8
    if docker run --rm --network "$NET" postgres:17 sh -c "timeout 6 pg_isready -h vf-pf-pg-$$ -p 5432 -U postgres 2>/dev/null" | grep -q 'accepting connections'; then
      ok "容器间网络" "pg_isready accepting connections"
    else
      bad "容器间网络" "不通；高度怀疑 iptables-legacy 坑（见第 3 项与 PLAN）"
    fi
    docker rm -f -v "vf-pf-pg-$$" >/dev/null 2>&1  # -v：镜像声明的数据卷是匿名的，不带会每跑漏一个
  else
    bad "容器间网络" "探针容器启动失败"
  fi
  docker network rm "$NET" >/dev/null 2>&1
else
  info "容器间网络" "无法创建临时网络，跳过"
fi

# 5 持久目录与磁盘
touch /var/tmp/.vf-preflight 2>/dev/null && rm -f /var/tmp/.vf-preflight && ok "/var/tmp" 可写 || bad "/var/tmp" 不可写
DF=$(df -Pm /var/tmp 2>/dev/null | awk 'NR==2{print $4}')
[ -n "$DF" ] && [ "$DF" -gt 4096 ] && ok "磁盘" "/var/tmp 剩余 ${DF}MB（>4GB）" || info "磁盘" "剩余 ${DF:-?}MB，压测与长期运行建议 >4GB（bars_1m 见 README 容量参考）"

# 6 命名卷
# 旧基线（random-v1）只作回滚保留；新基线（random-v2）是 compose 默认项目在用的卷。
for v in voyage-feed-v2_db-data voyage-feed-v2_test-db-data market-simulator-full-v2_db-data market-simulator-scale-v2_db-data; do
  docker volume inspect "$v" >/dev/null 2>&1 && info "卷 $v" "存在（新基线，按 PLAN 数据卷现状核对）" || info "卷 $v" "不存在（首次 up 时创建）"
done
for v in voyage-feed_db-data voyage-feed_test-db-data market-simulator-full_db-data market-simulator-scale_db-data; do
  docker volume inspect "$v" >/dev/null 2>&1 && info "卷 $v" "存在（旧基线，回滚用，不要删）" || info "卷 $v" "不存在"
done
ANON=$(docker volume ls -q | grep -cvE '^(voyage-feed|market-simulator)' || true)
[ "${ANON:-0}" -gt 0 ] && info "匿名卷" "发现 ${ANON} 个非项目卷，清理需单独授权" || ok "匿名卷" 无

echo "== 结果：$PASS 通过 / $FAIL 失败 =="
[ "$FAIL" -eq 0 ]
