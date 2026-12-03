#!/bin/bash

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m'

log() { echo -e "$1"; }
ok() { log "${GREEN}[OK]${NC} $1"; }
info() { log "${BLUE}[INFO]${NC} $1"; }
warn() { log "${YELLOW}[WARN]${NC} $1"; }
err() { log "${RED}[ERR]${NC} $1"; exit 1; }

INSTALL_DIR="/opt/lxdapi"
CONFIG_FILE="$INSTALL_DIR/configs/config.yaml"
BACKUP_DIR="$INSTALL_DIR/backup"
SERVICE_NAME="lxdapi"
UPDATED_FILES=()

check_environment() {
    local tool
    info "检测运行环境..."

    if (( EUID != 0 )); then
        err "请以管理员权限运行更新脚本"
    fi
    if [ ! -d "$INSTALL_DIR" ]; then
        err "未检测到 lxdapi 安装目录: $INSTALL_DIR"
    fi
    if [ ! -f "$CONFIG_FILE" ]; then
        err "未找到配置文件: $CONFIG_FILE"
    fi
    for tool in tar awk install systemctl; do
        command -v "$tool" >/dev/null 2>&1 || err "缺少必要命令: $tool"
    done
    if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
        err "缺少下载工具，请安装 curl 或 wget"
    fi

    ok "环境检测通过"
}

detect_arch() {
    info "检测系统架构..."
    sys_arch=$(uname -m)
    case $sys_arch in
        x86_64)
            ARCH="amd64"
            ok "检测到架构: x86_64"
            ;;
        aarch64|arm64)
            ARCH="arm64"
            ok "检测到架构: $sys_arch"
            ;;
        *)
            err "不支持的架构: $sys_arch"
            ;;
    esac
}

get_current_version() {
    if [ -f "$INSTALL_DIR/lxdapi-$ARCH" ]; then
        CURRENT_VERSION=$(stat -c %y "$INSTALL_DIR/lxdapi-$ARCH" 2>/dev/null | cut -d' ' -f1)
    else
        CURRENT_VERSION="未安装"
    fi
    info "当前版本: $CURRENT_VERSION"
}

read_choice() {
    local answer

    if [[ -c /dev/tty ]] && {
        printf '%s [%s]: ' "$2" "$3" >&3
        IFS= read -r answer <&3
    } 2>/dev/null 3<>/dev/tty; then
        printf -v "$1" '%s' "${answer:-$3}"
    else
        info "无法从控制终端读取输入，$2 使用默认值: $3"
        printf -v "$1" '%s' "$3"
    fi
}

valid_version() {
    [[ "$1" =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ && "$1" != *..* ]]
}

get_latest_version() {
    local download_source api_url release_response
    info "获取最新版本..."

    while true; do
        read_choice download_source "请选择下载源 github/gitee" github
        if [[ "$download_source" =~ ^(github|gitee)$ ]]; then
            break
        else
            warn "请输入 github 或 gitee"
        fi
    done

    if [[ "$download_source" == "github" ]]; then
        api_url="https://api.github.com/repos/xkatld/lxdapi-web-server/releases/latest"
        BASE_URL="https://github.com/xkatld/lxdapi-web-server/releases/download"
    else
        api_url="https://gitee.com/api/v5/repos/xkatld/lxdapi-web-server/releases/latest"
        BASE_URL="https://gitee.com/xkatld/lxdapi-web-server/releases/download"
    fi

    if command -v curl >/dev/null 2>&1; then
        release_response=$(curl -fS -s --connect-timeout 10 --max-time 30 "$api_url") || err "查询 $download_source 最新版本失败，请检查网络连接或接口状态"
    else
        release_response=$(wget -nv --timeout=10 --tries=1 -O - "$api_url") || err "查询 $download_source 最新版本失败，请检查网络连接或接口状态"
    fi
    LATEST_VERSION=$(awk 'match($0, /"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"/) {
        tag = substr($0, RSTART, RLENGTH)
        sub(/^"tag_name"[[:space:]]*:[[:space:]]*"/, "", tag)
        sub(/"$/, "", tag)
        print tag
        exit
    }' <<< "$release_response")
    valid_version "$LATEST_VERSION" || err "$download_source 接口未返回有效的最新版本号"

    info "最新版本: $LATEST_VERSION"
    read_choice UPDATE_VERSION "请输入更新版本" "$LATEST_VERSION"
    valid_version "$UPDATE_VERSION" || err "版本号须以字母或数字开头，仅允许字母、数字、点、下划线、加号和连字符，且不得包含连续两个点"
    ok "更新版本: $UPDATE_VERSION"
}

service_unit_exists() {
    local load_state

    load_state=$(systemctl show --property=LoadState --value "$SERVICE_NAME.service" 2>/dev/null) &&
        [[ -n "$load_state" && "$load_state" != not-found ]]
}

stop_service() {
    info "停止 $SERVICE_NAME 服务..."
    
    if systemctl is-active --quiet $SERVICE_NAME; then
        systemctl stop $SERVICE_NAME
        sleep 2
        if systemctl is-active --quiet $SERVICE_NAME; then
            err "无法停止 $SERVICE_NAME 服务"
        fi
        ok "服务已停止"
    else
        warn "服务未运行"
    fi
}

list_plugin_files() {
    local root_dir="$1" file

    for file in "$root_dir"/plugins/nginx/*.{tmpl,md,sh} \
        "$root_dir/plugins/opengfw/bin/OpenGFW-linux-$ARCH" \
        "$root_dir"/plugins/opengfw/data/*.dat; do
        if [[ -f "$file" || -L "$file" ]]; then
            printf '%s\0' "${file#"$root_dir"/}"
        fi
    done
}

backup_files() {
    local file
    info "备份当前文件..."
    
    BACKUP_TIME=$(date +%Y%m%d_%H%M%S)
    BACKUP_PATH="$BACKUP_DIR/$BACKUP_TIME"
    mkdir -p "$BACKUP_DIR" && mkdir "$BACKUP_PATH" || return 1
    
    cp -p "$CONFIG_FILE" "$BACKUP_PATH/config.yaml" || return 1
    ok "配置文件已备份到: $BACKUP_PATH/config.yaml"
    
    if [[ -f "$INSTALL_DIR/lxdapi-$ARCH" || -L "$INSTALL_DIR/lxdapi-$ARCH" ]]; then
        cp -aT "$INSTALL_DIR/lxdapi-$ARCH" "$BACKUP_PATH/lxdapi-$ARCH" || return 1
        ok "二进制文件已备份"
    fi
    
    if [ -d "$INSTALL_DIR/certs" ]; then
        cp -r "$INSTALL_DIR/certs" "$BACKUP_PATH/certs" || return 1
        ok "证书文件已备份"
    fi
    
    if [ -f "$INSTALL_DIR/lxdapi.db" ]; then
        cp "$INSTALL_DIR/lxdapi.db" "$BACKUP_PATH/lxdapi.db" || return 1
        ok "数据库文件已备份"
    fi

    while IFS= read -r -d '' file; do
        mkdir -p "$BACKUP_PATH/${file%/*}" || return 1
        cp -aT "$INSTALL_DIR/$file" "$BACKUP_PATH/$file" || return 1
    done < <(list_plugin_files "$INSTALL_DIR")
    ok "插件静态资源备份完成"
}

install_update_file() {
    local release_dir="$1" file="$2" mode="$3"

    if [[ -L "$release_dir/$file" || -d "$INSTALL_DIR/$file" ]]; then
        warn "无法更新文件: $file"
        return 1
    fi

    UPDATED_FILES+=("$file")
    install -m "$mode" -T "$release_dir/$file" "$INSTALL_DIR/$file"
}

update_files() {
    local release_dir="$1" dir file mode

    for dir in plugins plugins/nginx plugins/opengfw plugins/opengfw/bin plugins/opengfw/data; do
        if [[ -L "$INSTALL_DIR/$dir" ]]; then
            warn "插件目录为符号链接: $dir"
            return 1
        fi
    done

    install_update_file "$release_dir" "lxdapi-$ARCH" 755 || return 1
    mkdir -p "$INSTALL_DIR/plugins/nginx" "$INSTALL_DIR/plugins/opengfw/bin" "$INSTALL_DIR/plugins/opengfw/data" || return 1

    while IFS= read -r -d '' file; do
        case "$file" in
            *.sh|plugins/opengfw/bin/*) mode=755 ;;
            *) mode=644 ;;
        esac
        install_update_file "$release_dir" "$file" "$mode" || return 1
    done < <(list_plugin_files "$release_dir")
}

download_latest() {
    local download_url temp_dir release_dir package_file
    local -a download_command
    info "下载版本 $UPDATE_VERSION..."
    
    download_url="${BASE_URL}/${UPDATE_VERSION}/lxdapi-linux-${ARCH}.tar.gz"
    info "下载地址: $download_url"
    temp_dir=$(mktemp -d) || return 1
    release_dir="$temp_dir/release"
    package_file="$temp_dir/package.tar.gz"

    if command -v wget >/dev/null 2>&1; then
        download_command=(wget -nv --show-progress --timeout=30 --tries=1 -O)
    else
        download_command=(curl -fSL --connect-timeout 10 --max-time 600 -o)
    fi
    if ! "${download_command[@]}" "$package_file" "$download_url"; then
        rm -rf -- "$temp_dir"
        warn "发布包下载失败，请检查网络连接及版本发布地址: $download_url"
        return 1
    fi
    ok "下载完成"
    
    info "解压文件..."
    if ! mkdir "$release_dir" || ! tar -xzf "$package_file" -C "$release_dir" --strip-components=1; then
        rm -rf -- "$temp_dir"
        warn "解压失败"
        return 1
    fi
    if [ ! -f "$release_dir/lxdapi-$ARCH" ]; then
        rm -rf -- "$temp_dir"
        warn "解压后未找到可执行文件"
        return 1
    fi
    
    ok "解压完成"
    
    info "更新文件..."
    if ! update_files "$release_dir"; then
        rm -rf -- "$temp_dir"
        warn "文件更新失败"
        return 1
    fi
    rm -rf -- "$temp_dir"
    
    ok "文件更新完成"
}

check_acme_config() {
    info "检查配置文件中的 plugins.acme 配置节..."

    if [ ! -f "$CONFIG_FILE" ]; then
        warn "未找到配置文件: $CONFIG_FILE"
        return
    fi

    if ! grep -Eq '^[[:space:]]*plugins:[[:space:]]*(\{\})?[[:space:]]*(#.*)?$' "$CONFIG_FILE"; then
        if [ -s "$CONFIG_FILE" ] && [ -n "$(tail -c 1 "$CONFIG_FILE")" ]; then
            printf '\n' >> "$CONFIG_FILE"
        fi
        cat >> "$CONFIG_FILE" << 'EOF'

plugins:
  acme:
    enabled: false
    cert_dir: "certs/acme"
EOF
        warn "检测到缺少 plugins 配置节，已自动补全 plugins.acme 默认配置"
    else
        local tmp_cfg
        tmp_cfg=$(mktemp)
        awk '
            BEGIN {
                in_plugins = 0
                in_acme = 0
                plugins_indent = ""
                sub_indent = ""
                acme_indent = ""
                acme_sub_indent = ""
                has_acme = 0
                has_enabled = 0
                has_cert_dir = 0
                acme_inserted = 0
            }
            function indent_of(s,    m) {
                match(s, /^[[:space:]]*/)
                return substr(s, 1, RLENGTH)
            }
            function flush_acme_missing() {
                if (in_acme) {
                    if (acme_sub_indent == "") {
                        acme_sub_indent = acme_indent "  "
                    }
                    if (!has_enabled) {
                        print acme_sub_indent "enabled: false"
                    }
                    if (!has_cert_dir) {
                        print acme_sub_indent "cert_dir: \"certs/acme\""
                    }
                    in_acme = 0
                }
            }
            function flush_plugins_missing() {
                flush_acme_missing()
                if (in_plugins && !has_acme && !acme_inserted) {
                    if (sub_indent == "") {
                        sub_indent = plugins_indent "  "
                    }
                    print sub_indent "acme:"
                    print sub_indent "  enabled: false"
                    print sub_indent "  cert_dir: \"certs/acme\""
                    acme_inserted = 1
                }
                in_plugins = 0
            }
            {
                raw = $0
                cur_indent = indent_of(raw)
                if (raw ~ /^[[:space:]]*plugins:[[:space:]]*(\{\})?[[:space:]]*(#.*)?$/) {
                    plugins_indent = cur_indent
                    in_plugins = 1
                    sub_indent = ""
                    has_acme = 0
                    acme_inserted = 0
                    if (raw ~ /\{\}/) {
                        sub(/\{\}/, "", raw)
                        sub(/[[:space:]]+$/, "", raw)
                    }
                    print raw
                    next
                }
                if (in_plugins) {
                    if (raw !~ /^[[:space:]]*$/ && raw !~ /^[[:space:]]*#/ && length(cur_indent) <= length(plugins_indent)) {
                        flush_plugins_missing()
                    } else {
                        if (raw !~ /^[[:space:]]*$/ && raw !~ /^[[:space:]]*#/) {
                            if (sub_indent == "") {
                                sub_indent = cur_indent
                            }
                            if (in_acme && length(cur_indent) <= length(acme_indent)) {
                                flush_acme_missing()
                            }
                            if (!in_acme && length(cur_indent) == length(sub_indent) && raw ~ /^[[:space:]]*acme:[[:space:]]*(\{\})?[[:space:]]*(#.*)?$/) {
                                has_acme = 1
                                in_acme = 1
                                acme_indent = cur_indent
                                acme_sub_indent = ""
                                has_enabled = 0
                                has_cert_dir = 0
                                if (raw ~ /\{\}/) {
                                    sub(/\{\}/, "", raw)
                                    sub(/[[:space:]]+$/, "", raw)
                                }
                                print raw
                                next
                            }
                            if (in_acme && length(cur_indent) > length(acme_indent)) {
                                if (acme_sub_indent == "") {
                                    acme_sub_indent = cur_indent
                                }
                                if (raw ~ /^[[:space:]]*enabled:[[:space:]]*/) {
                                    has_enabled = 1
                                }
                                if (raw ~ /^[[:space:]]*cert_dir:[[:space:]]*/) {
                                    has_cert_dir = 1
                                }
                            }
                        }
                        print raw
                        next
                    }
                }
                print raw
            }
            END {
                if (in_plugins) {
                    flush_plugins_missing()
                }
            }
        ' "$CONFIG_FILE" > "$tmp_cfg" && mv "$tmp_cfg" "$CONFIG_FILE"
        ok "已检查并幂等补全配置文件中的 plugins.acme 配置节"
    fi

    if awk '
        /^[[:space:]]*plugins:/ { in_plugins=1; p_ind=match($0, /[^[:space:]]/); next }
        in_plugins && !/^[[:space:]]*$/ && !/^[[:space:]]*#/ && match($0, /[^[:space:]]/) <= p_ind { in_plugins=0; in_acme=0 }
        in_plugins && /^[[:space:]]+acme:/ { in_acme=1; a_ind=match($0, /[^[:space:]]/); next }
        in_acme && !/^[[:space:]]*$/ && !/^[[:space:]]*#/ && match($0, /[^[:space:]]/) <= a_ind { in_acme=0 }
        in_acme && /^[[:space:]]+enabled:[[:space:]]*true/ { enabled=1 }
        END { exit(enabled ? 0 : 1) }
    ' "$CONFIG_FILE"; then
        if [ ! -d "/var/www/html" ]; then
            mkdir -p /var/www/html/.well-known/acme-challenge
            chmod -R 755 /var/www/html
            info "已自动创建 ACME 验证目录: /var/www/html"
        fi
    fi
}

start_service() {
    info "启动 $SERVICE_NAME 服务..."
    
    systemctl daemon-reload
    systemctl start $SERVICE_NAME
    
    info "等待服务启动..."
    for i in {1..10}; do
        printf "\r[%-10s] %d/10s" "$(printf '#%.0s' $(seq 1 $i))" "$i"
        sleep 1
    done
    echo
    
    if systemctl is-active --quiet $SERVICE_NAME; then
        ok "服务已启动"
    else
        warn "服务启动失败，查看日志:"
        journalctl -u $SERVICE_NAME -n 10 --no-pager
        return 1
    fi
}

show_result() {
    echo
    echo "========================================"
    echo "        lxdapi 更新完成"
    echo "========================================"
    echo
    info "更新前版本: $CURRENT_VERSION"
    info "更新后版本: $UPDATE_VERSION"
    info "备份目录: $BACKUP_PATH"
    echo
    info "===== 服务状态 ====="
    systemctl status $SERVICE_NAME --no-pager | head -10
}

rollback() {
    local file restore_failed=0
    warn "执行回滚..."
    
    if [ -z "$BACKUP_PATH" ] || [ ! -d "$BACKUP_PATH" ]; then
        err "无法回滚：备份目录不存在"
    fi
    
    for file in "${UPDATED_FILES[@]}"; do
        if [[ -e "$BACKUP_PATH/$file" || -L "$BACKUP_PATH/$file" ]]; then
            if cp -aT --remove-destination "$BACKUP_PATH/$file" "$INSTALL_DIR/$file"; then
                continue
            fi
        elif rm -f -- "$INSTALL_DIR/$file"; then
            continue
        fi
        warn "文件回滚失败: $file"
        restore_failed=1
    done

    if ! cp -pT -- "$BACKUP_PATH/config.yaml" "$CONFIG_FILE"; then
        warn "配置文件回滚失败: $CONFIG_FILE"
        restore_failed=1
    fi
    if [ "$restore_failed" -ne 0 ]; then
        err "回滚失败，请检查备份目录: $BACKUP_PATH"
    fi

    ok "文件回滚完成，已还原配置文件"
    if service_unit_exists; then
        systemctl restart "$SERVICE_NAME" || err "文件已回滚，但服务重启失败"
        ok "回滚后服务已重启"
    else
        warn "未检测到 $SERVICE_NAME 服务单元，已跳过重启"
    fi
}

main() {
    local confirm
    echo
    echo "========================================"
    echo "        LXDAPI 更新脚本"
    echo "        by Github-xkatld"
    echo "========================================"
    echo
    
    check_environment
    detect_arch
    get_current_version
    get_latest_version
    
    echo
    read_choice confirm "确认更新 y/n" y
    
    if [[ ! "$confirm" =~ ^[yY]$ ]]; then
        info "已取消更新"
        exit 0
    fi
    
    echo
    stop_service
    if ! backup_files; then
        systemctl start "$SERVICE_NAME" || warn "备份失败后服务启动失败"
        err "文件备份失败"
    fi
    
    if download_latest; then
        check_acme_config
        if start_service; then
            show_result
            return 0
        fi
        if systemctl is-active --quiet "$SERVICE_NAME" || service_unit_exists; then
            systemctl stop "$SERVICE_NAME" || warn "停止 $SERVICE_NAME 服务失败，继续回滚文件"
        fi
    fi
    rollback
    exit 1
}

main "$@"
