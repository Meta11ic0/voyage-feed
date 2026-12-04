#!/bin/sh
# preflight.sh 第 3 项（iptables-legacy 判法）的桩测试。用法：sh scripts/preflight_test.sh
# 在 PATH 前面放按场景输出固定内容的假 sudo、假 iptables，以及让其余检查项全部通过的假 docker 与假 go，
# 跑真实的 preflight.sh，断言「iptables-legacy」那一行、nat 提示行有没有出现、有没有调用 sudo，以及脚本退出码。
# 不触碰真实的 sudo 与 iptables。主机上直接跑；要放进别的目录时把 preflight.sh 与本文件放在一起。
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
PASS=0; FAIL=0

# check <场景> <期望结果 OK|INFO|FAIL> <该行必须含的文本，用 | 分隔，可为空> <是否应调用 sudo yes|no> <nat 提示行 yes|no> <输出>
check() {
  scenario=$1; want=$2; need=$3; sudo_want=$4; nat_want=$5; out=$6; code=$7
  line=$(printf '%s\n' "$out" | grep -E '^iptables-legacy +(OK|INFO|FAIL) ' | head -n 1)
  problems=""
  got=$(printf '%s' "$line" | awk '{print $2}')
  [ "$got" = "$want" ] || problems="结果是 ${got:-无}，应为 $want；"
  oldIFS=$IFS; IFS='|'
  for part in $need; do
    [ -n "$part" ] || continue
    printf '%s' "$line" | grep -qF -- "$part" || problems="$problems 缺「$part」；"
  done
  IFS=$oldIFS
  if printf '%s\n' "$out" | grep -Eq '^iptables-legacy nat +INFO +旧式 nat 表'; then nat=yes; else nat=no; fi
  [ "$nat" = "$nat_want" ] || problems="$problems nat 提示行出现=$nat，应为 $nat_want；"
  if [ "$sudo_want" = yes ] && [ ! -s "$CALLED" ]; then problems="$problems 没有调用 sudo；"
  elif [ "$sudo_want" = no ] && [ -s "$CALLED" ]; then problems="$problems 不应调用 sudo；"
  fi
  if [ "$want" = FAIL ] && [ "$code" -eq 0 ]; then problems="$problems FAIL 时脚本退出码应为非零；"
  elif [ "$want" != FAIL ] && [ "$code" -ne 0 ]; then problems="$problems 非 FAIL 时脚本退出码应为零，实际 $code；"
  fi
  if [ -z "$problems" ]; then
    printf 'PASS  %s\n' "$scenario"; PASS=$((PASS+1))
  else
    printf 'FAIL  %s：%s\n' "$scenario" "$problems"; FAIL=$((FAIL+1))
  fi
}

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir "$TMP/bin"
CALLED="$TMP/sudo-called"
NAMES="$TMP/names"
ROOTNAMES="$TMP/rootnames"
echo filter >"$ROOTNAMES"
: >"$NAMES"
MISSING="$TMP/missing"
UNREADABLE="$TMP/unreadable"
: >"$UNREADABLE"; chmod 000 "$UNREADABLE"

cat >"$TMP/bin/sudo" <<EOF
#!/bin/sh
# 假 sudo：记录被调用过，再按场景输出。
echo called >>"$CALLED"
case "\$VF_TEST_SCENARIO" in
  nosudo) echo "sudo: a password is required" >&2; exit 1 ;;
esac
case "\$1 \$2" in
  "-n true") exit 0 ;;
  "-n cat") case "\$VF_TEST_SCENARIO" in
      nofilter) printf 'nat\nmangle\n' ;;
      catfail) echo "cat: 权限不够（模拟）" >&2; exit 1 ;;
      *) printf 'filter\nnat\n' ;;
    esac ;;
  "-n iptables-legacy") case "\$VF_TEST_SCENARIO" in
      drop) printf -- '-P FORWARD DROP\n' ;;
      accept-empty) printf -- '-P FORWARD ACCEPT\n' ;;
      accept-docker) printf -- '-P FORWARD ACCEPT\n-A FORWARD -j DOCKER-USER\n-A FORWARD -j DOCKER-ISOLATION-STAGE-1\n' ;;
      accept-docker-tail) printf -- '-P FORWARD ACCEPT\n-A FORWARD -i br0 -o docker0 -j DOCKER\n' ;;
      accept-goto-docker) printf -- '-P FORWARD ACCEPT\n-A FORWARD -g DOCKER-USER\n' ;;
      accept-other) printf -- '-P FORWARD ACCEPT\n-A FORWARD -s 10.0.0.0/8 -j DROP\n' ;;
      accept-docker0) printf -- '-P FORWARD ACCEPT\n-A FORWARD -i docker0 -o docker0 -j ACCEPT\n-A FORWARD -m comment --comment "DOCKER-USER 残留" -j DROP\n' ;;
      accept-empty-comment) printf -- '# Warning: iptables-legacy tables present（模拟的注释行）\n-P FORWARD ACCEPT\n' ;;
      drop-docker) printf -- '-P FORWARD DROP\n-A FORWARD -j DOCKER-USER\n-A FORWARD -j DOCKER-FORWARD\n' ;;
      cmdfail) echo "iptables-legacy: 模拟的命令失败" >&2; exit 3 ;;
      unparseable) echo "某种无法识别的输出" ;;
      *) echo "未知场景" >&2; exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
EOF
cat >"$TMP/bin/iptables" <<'EOF'
#!/bin/sh
# 假 iptables：只回应 --version，按场景报自己是哪一种后端。
case "$VF_TEST_SCENARIO" in
  legacy-backend) echo "iptables v1.8.10 (legacy)" ;;
  *) echo "iptables v1.8.10 (nf_tables)" ;;
esac
EOF
cat >"$TMP/bin/iptables-legacy" <<'EOF'
#!/bin/sh
# 假 iptables-legacy：只在以 root 直接执行的场景里被调用。
case "$VF_TEST_SCENARIO" in
  root-direct) printf -- '-P FORWARD ACCEPT\n' ;;
  *) echo "不该被调用的场景：$VF_TEST_SCENARIO" >&2; exit 2 ;;
esac
EOF
mkdir "$TMP/rootbin"
cat >"$TMP/rootbin/id" <<'EOF'
#!/bin/sh
# 假 id：让脚本以为自己以 root 运行，从而默认不使用 sudo。
echo 0
EOF
cat >"$TMP/bin/docker" <<'EOF'
#!/bin/sh
# 假 docker：让脚本里其余与 docker 有关的检查项通过或降为 INFO，不影响退出码与对 iptables-legacy 的断言。
case "$1 $2" in
  "version --format") echo "29.1.3" ;;
  "compose version") echo "Docker Compose version v5.8.0" ;;
  "image inspect") exit 0 ;;
  "network create") exit 1 ;;
  "volume inspect") exit 0 ;;
  "volume ls") exit 0 ;;
  *) exit 1 ;;
esac
EOF
cat >"$TMP/bin/go" <<'EOF'
#!/bin/sh
# 假 go：只回应 version。
echo "go version go1.25.14 linux/amd64"
EOF
chmod +x "$TMP/bin/"* "$TMP/rootbin/"*

# run <场景> <清单文件路径>：设置 OUT 与 CODE 两个全局变量
run() {
  : >"$CALLED"
  # 第三个参数是提权方式；传 default 时不设 VF_PRIV，让脚本按 id 自行判断（配合假的 id 与 iptables-legacy）。
  if [ "${3-sudo -n}" = default ]; then
    unset VF_PRIV
    VF_TEST_SCENARIO=$1 VF_LEGACY_NAMES=$2 VF_IPTABLES="$TMP/bin/iptables" PATH="$TMP/rootbin:$TMP/bin:$PATH" sh "$HERE/preflight.sh" 2>/dev/null
  else
    VF_TEST_SCENARIO=$1 VF_LEGACY_NAMES=$2 VF_PRIV="${3-sudo -n}" VF_IPTABLES="$TMP/bin/iptables" PATH="$TMP/bin:$PATH" sh "$HERE/preflight.sh" 2>/dev/null
  fi
}
# expect <场景> <清单文件路径> <期望结果> <必须含> <应调用 sudo> <nat 行>
expect() {
  OUT=$(run "$1" "$2" "${7-sudo -n}"); CODE=$?
  check "$1" "$3" "$4" "$5" "$6" "$OUT" "$CODE"
}

expect nomodule           "$MISSING" OK   "旧式 iptables 模块未加载"                 no  no
expect legacy-backend     "$NAMES"   OK   "系统 iptables 是旧式后端"                 no  no
expect nosudo             "$UNREADABLE" INFO "sudo 不可用"                           yes yes
expect nofilter           "$NAMES"   OK   "旧式 filter 表不存在"                     yes yes
expect catfail            "$NAMES"   INFO "读不到旧式表清单"                         yes yes
expect drop               "$NAMES"   FAIL "-P FORWARD DROP|属误报"                  yes yes
expect accept-empty       "$NAMES"   OK   "没有规则"                                 yes yes
expect accept-docker      "$NAMES"   FAIL "-j DOCKER-USER|-j DOCKER-ISOLATION-STAGE-1" yes yes
expect accept-docker-tail "$NAMES"   FAIL "-j DOCKER"                                yes yes
expect accept-goto-docker "$NAMES"   FAIL "-g DOCKER-USER"                           yes yes
expect accept-other       "$NAMES"   INFO "-s 10.0.0.0/8 -j DROP"                    yes yes
expect accept-docker0      "$NAMES"   INFO "docker0"                                   yes yes
expect accept-empty-comment "$NAMES" OK   "没有规则"                                   yes yes
expect drop-docker        "$NAMES"   FAIL "-P FORWARD DROP|-j DOCKER-USER"            yes yes
expect cmdfail            "$NAMES"   INFO "退出码 3"                                 yes yes
expect unparseable        "$NAMES"   INFO "无法识别"                                 yes yes
# 以 root 运行、清单文件可直接读：脚本默认不使用 sudo，直接执行 iptables-legacy。
expect root-direct        "$ROOTNAMES" OK   "没有规则"                                   no  yes default

echo "== preflight 桩测试：$PASS 通过 / $FAIL 失败 =="
[ "$FAIL" -eq 0 ]
