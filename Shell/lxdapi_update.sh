#!/bin/bash

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m'

log() { echo -e "$1"; }
ok() { log "${GREEN}[正确]${NC} $1"; }
info() { log "${BLUE}[提示]${NC} $1"; }
warn() { log "${YELLOW}[注意]${NC} $1"; }
err() { log "${RED}[错误]${NC} $1"; exit 1; }

INSTALL_DIR="/opt/lxdapi"
CONFIG_FILE="$INSTALL_DIR/configs/config.yaml"
BACKUP_DIR="$INSTALL_DIR/backup"
SERVICE_NAME="lxdapi"
SERVICE_FILE="/etc/systemd/system/$SERVICE_NAME.service"
PLUGIN_DIRS=(plugins plugins/nginx plugins/opengfw plugins/opengfw/bin plugins/opengfw/data)
updated_files=()
created_dirs=()
created_acme_dirs=()
backup_path=
work_dir=
service_was_active=false
stop_attempted=false
start_attempted=false
update_succeeded=false

check_environment() {
    local tool
    info "检测运行环境..."

    if (( EUID != 0 )); then
        err "请以管理员权限运行更新脚本"
    fi
    if [[ ! -d "$INSTALL_DIR" || -L "$INSTALL_DIR" ]]; then
        err "未检测到 lxdapi 安装目录: $INSTALL_DIR"
    fi
    if [[ ! -f "$CONFIG_FILE" || -L "$CONFIG_FILE" || -L "$INSTALL_DIR/configs" ]]; then
        err "未找到配置文件: $CONFIG_FILE"
    fi
    for tool in tar awk install systemctl flock cmp find timeout; do
        command -v "$tool" >/dev/null 2>&1 || err "缺少必要命令: $tool"
    done
    if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
        err "缺少下载工具，请安装 curl 或 wget"
    fi

    ok "环境检测通过"
}

check_legacy_nginx_config() {
    local nginx_enabled site target
    local -a residual_sites=()

    nginx_enabled=$(awk '
        {
            sub(/[[:space:]]*\043.*/, "")
            sub(/[[:space:]]+$/, "")
            if ($0 == "") next
            match($0, /^ */)
            indent = RLENGTH
            entry = substr($0, indent + 1)
            if (indent == 0) {
                in_plugins = (entry == "plugins:")
                plugins_indent = 0
                in_nginx = 0
                next
            }
            if (!in_plugins) next
            if (!plugins_indent) plugins_indent = indent
            if (indent == plugins_indent) {
                in_nginx = (entry == "nginx:")
                nginx_indent = 0
                next
            }
            if (!in_nginx) next
            if (!nginx_indent) nginx_indent = indent
            if (indent == nginx_indent && entry ~ /^enabled:[[:space:]]*/) {
                sub(/^enabled:[[:space:]]*/, "", entry)
                sub(/^["\047]/, "", entry)
                sub(/["\047]$/, "", entry)
                print tolower(entry)
                exit
            }
        }
    ' "$CONFIG_FILE") || err "无法读取 Nginx 插件配置"
    [ "$nginx_enabled" != true ] || return 0

    for site in "$INSTALL_DIR"/plugins/nginx/conf/sites/*.conf; do
        if [ -f "$site" ] || [ -L "$site" ]; then
            residual_sites+=("$site")
        fi
    done

    for site in /etc/nginx/nginx.conf /etc/nginx/conf.d/*.conf /etc/nginx/sites-enabled/*; do
        if [ "$site" = /etc/nginx/conf.d/lxdapi.conf ]; then
            if [ -f "$site" ] || [ -L "$site" ]; then
                residual_sites+=("$site")
            fi
            continue
        fi
        target=
        if [ -L "$site" ]; then
            target=$(readlink -m -- "$site" || true)
        fi
        if [[ "$target" == "$INSTALL_DIR/plugins/nginx/"* ]] ||
            { [ -f "$site" ] && grep -Fq -- "$INSTALL_DIR/plugins/nginx/" "$site"; }; then
            residual_sites+=("$site")
        fi
    done

    [ "${#residual_sites[@]}" -gt 0 ] || return 0
    if [ -z "$nginx_enabled" ]; then
        warn "旧配置缺少 plugins.nginx.enabled 或未设置其值，发现 LXDAPI 的 Nginx 历史站点或引用"
    else
        warn "plugins.nginx.enabled 未启用，发现 LXDAPI 的 Nginx 历史站点或引用"
    fi
    printf '  %s\n' "${residual_sites[@]}"
    warn "如不再使用这些站点，请备份并将专用站点文件移出 Nginx 加载目录，或从共享配置中移除对应引用"
    warn "完成隔离后，请执行 nginx -t，检查通过再执行 systemctl reload nginx"
}

harden_private_dir() {
    local private_dir="$1"
    [ ! -L "$private_dir" ] || { warn "私有目录不能是符号链接: $private_dir"; return 1; }
    [ -d "$private_dir" ] || return 0
    chown -R root:root "$private_dir" || { warn "无法设置目录属主: $private_dir"; return 1; }
    find "$private_dir" -type d -exec chmod 0700 {} + || { warn "无法收紧目录权限: $private_dir"; return 1; }
    find "$private_dir" -type f -exec chmod 0600 {} + || { warn "无法收紧文件权限: $private_dir"; return 1; }
}

harden_permissions() {
    local db_file
    chown root:root "$INSTALL_DIR" || { warn "无法设置安装目录属主"; return 1; }
    chmod 0700 "$INSTALL_DIR" || { warn "无法收紧安装目录权限"; return 1; }
    harden_private_dir "$INSTALL_DIR/configs" || return 1
    harden_private_dir "$INSTALL_DIR/certs" || return 1
    for db_file in "$INSTALL_DIR"/lxdapi.db{,-wal,-shm,-journal}; do
        [ ! -L "$db_file" ] || { warn "数据库文件不能是符号链接: $db_file"; return 1; }
        [ -f "$db_file" ] || continue
        chown root:root "$db_file" && chmod 0600 "$db_file" || { warn "无法收紧数据库权限: $db_file"; return 1; }
    done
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
    if ! service_unit_exists && ! systemctl is-active --quiet "$SERVICE_NAME"; then
        return 0
    fi
    if ! systemctl stop "$SERVICE_NAME" || systemctl is-active --quiet "$SERVICE_NAME"; then
        warn "无法停止 $SERVICE_NAME 服务"
        return 1
    fi
    ok "服务已停止"
}

check_update_paths() {
    local path file
    for path in "${PLUGIN_DIRS[@]}" configs backup certs; do
        if [[ -L "$INSTALL_DIR/$path" || ( -e "$INSTALL_DIR/$path" && ! -d "$INSTALL_DIR/$path" ) ]]; then
            warn "安装路径不是有效目录: $path"
            return 1
        fi
    done
    for path in "lxdapi-$ARCH" lxdapi.db{,-wal,-shm,-journal}; do
        if [[ -L "$INSTALL_DIR/$path" || ( -e "$INSTALL_DIR/$path" && ! -f "$INSTALL_DIR/$path" ) ]]; then
            warn "安装路径不是有效文件: $path"
            return 1
        fi
    done
    if [[ ! -f "$INSTALL_DIR/lxdapi-$ARCH" ]]; then
        warn "未找到待更新的可执行文件"
        return 1
    fi
    while IFS= read -r -d '' file; do
        if [[ -L "$INSTALL_DIR/$file" || ( -e "$INSTALL_DIR/$file" && ! -f "$INSTALL_DIR/$file" ) ]]; then
            warn "插件资源不是有效文件: $file"
            return 1
        fi
    done < <(list_plugin_files "$INSTALL_DIR")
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
    local file db_file
    info "备份当前文件..."
    install -d -o root -g root -m 0700 "$BACKUP_DIR" || return 1
    backup_path=$(mktemp -d "$BACKUP_DIR/$(date +%Y%m%d_%H%M%S).XXXXXX") || return 1
    install -o root -g root -m 0600 "$CONFIG_FILE" "$backup_path/config.yaml" || return 1
    cp -aT -- "$INSTALL_DIR/lxdapi-$ARCH" "$backup_path/lxdapi-$ARCH" || return 1

    if [[ -e "$SERVICE_FILE" || -L "$SERVICE_FILE" ]]; then
        cp -aT -- "$SERVICE_FILE" "$backup_path/$SERVICE_NAME.service" || return 1
    fi
    if [[ -d "$INSTALL_DIR/certs" ]]; then
        cp -aT -- "$INSTALL_DIR/certs" "$backup_path/certs" || return 1
        harden_private_dir "$backup_path/certs" || return 1
    fi
    for db_file in "$INSTALL_DIR"/lxdapi.db{,-wal,-shm,-journal}; do
        [[ -f "$db_file" ]] || continue
        install -o root -g root -m 0600 "$db_file" "$backup_path/${db_file##*/}" || return 1
    done
    while IFS= read -r -d '' file; do
        mkdir -p "$backup_path/${file%/*}" || return 1
        cp -aT -- "$INSTALL_DIR/$file" "$backup_path/$file" || return 1
    done < <(list_plugin_files "$INSTALL_DIR")
    ok "文件已备份到: $backup_path"
}

install_update_file() {
    local source_file="$1" file="$2" mode="$3" target="$INSTALL_DIR/$2"
    if [[ ! -f "$source_file" || -L "$source_file" || -L "$target" || ( -e "$target" && ! -f "$target" ) ]]; then
        warn "无法更新文件: $file"
        return 1
    fi
    updated_files+=("$file")
    install -o root -g root -m "$mode" -T -- "$source_file" "$target"
}

update_files() {
    local release_dir="$1" dir file mode
    install_update_file "$release_dir/lxdapi-$ARCH" "lxdapi-$ARCH" 0700 || return 1
    for dir in "${PLUGIN_DIRS[@]}"; do
        if [[ ! -d "$INSTALL_DIR/$dir" ]]; then
            mkdir -- "$INSTALL_DIR/$dir" || return 1
            created_dirs+=("$dir")
        fi
    done
    while IFS= read -r -d '' file; do
        case "$file" in
            *.sh|plugins/opengfw/bin/*) mode=0755 ;;
            *) mode=0644 ;;
        esac
        install_update_file "$release_dir/$file" "$file" "$mode" || return 1
    done < <(list_plugin_files "$release_dir")
}

validate_archive() (
    set -o pipefail
    local archive="$1" package="lxdapi-$ARCH"
    LC_ALL=C tar --quoting-style=escape -tzf "$archive" | awk -v package="$package" '
        {
            path = $0
            sub(/\/$/, "", path)
            if (path != package && index(path, package "/") != 1) bad = 1
            if (path ~ /(^|\/)\.\.?($|\/)|\/\/|\\/ || seen[path]++) bad = 1
            if (path == package "/" package) binary = 1
        }
        END { exit (bad || !binary) }
    ' || return 1
    LC_ALL=C tar --quoting-style=escape -tvzf "$archive" | awk '
        substr($0, 1, 1) !~ /^[-d]$/ { bad = 1 }
        END { exit bad }
    '
)

download_latest() {
    local download_url="$BASE_URL/$UPDATE_VERSION/lxdapi-linux-$ARCH.tar.gz"
    local package_file="$work_dir/package.tar.gz" release_dir="$work_dir/release"
    local -a download_command
    info "下载版本 $UPDATE_VERSION: $download_url"

    if command -v wget >/dev/null 2>&1; then
        download_command=(timeout 600 wget -nv --show-progress --timeout=30 --tries=1 -O)
    else
        download_command=(curl -fSL --connect-timeout 10 --max-time 600 -o)
    fi
    if ! "${download_command[@]}" "$package_file" "$download_url"; then
        warn "发布包下载失败，请检查网络连接及版本发布地址: $download_url"
        return 1
    fi
    if ! validate_archive "$package_file" || ! mkdir -- "$release_dir" ||
        ! tar --no-same-owner --no-same-permissions -xzf "$package_file" -C "$release_dir" --strip-components=1; then
        warn "发布包格式无效或解包失败"
        return 1
    fi
    if [[ ! -f "$release_dir/lxdapi-$ARCH" || -L "$release_dir/lxdapi-$ARCH" ]]; then
        warn "解包后未找到有效的可执行文件"
        return 1
    fi
    ok "发布包已下载并解包"
}

check_acme_config() {
    local tmp_cfg="$work_dir/config.yaml"
    info "检查配置文件中的 plugins.acme 配置节..."

    if ! grep -Eq '^plugins:' "$CONFIG_FILE"; then
        cat -- "$CONFIG_FILE" > "$tmp_cfg" || return 1
        printf '\nplugins:\n  acme:\n    enabled: false\n    cert_dir: "certs/acme"\n' >> "$tmp_cfg" || return 1
    else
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
        ' "$CONFIG_FILE" > "$tmp_cfg" || return 1
    fi

    if ! cmp -s -- "$CONFIG_FILE" "$tmp_cfg"; then
        install_update_file "$tmp_cfg" configs/config.yaml 0600 || return 1
        ok "已补全 plugins.acme 配置节"
    fi

    if awk '
        /^[[:space:]]*plugins:/ { in_plugins=1; p_ind=match($0, /[^[:space:]]/); next }
        in_plugins && !/^[[:space:]]*$/ && !/^[[:space:]]*#/ && match($0, /[^[:space:]]/) <= p_ind { in_plugins=0; in_acme=0 }
        in_plugins && /^[[:space:]]+acme:/ { in_acme=1; a_ind=match($0, /[^[:space:]]/); next }
        in_acme && !/^[[:space:]]*$/ && !/^[[:space:]]*#/ && match($0, /[^[:space:]]/) <= a_ind { in_acme=0 }
        in_acme && /^[[:space:]]+enabled:[[:space:]]*true/ { enabled=1 }
        END { exit(enabled ? 0 : 1) }
    ' "$CONFIG_FILE"; then
        if [[ ! -d /var/www/html/.well-known/acme-challenge ]]; then
            local dir
            for dir in /var/www /var/www/html /var/www/html/.well-known /var/www/html/.well-known/acme-challenge; do
                if [[ ! -d "$dir" ]]; then
                    mkdir -m 0755 -- "$dir" || return 1
                    created_acme_dirs+=("$dir")
                fi
            done
            info "已创建 ACME 验证目录"
        fi
    fi
}

start_service() {
    local second
    info "启动 $SERVICE_NAME 服务..."

    systemctl daemon-reload && systemctl start "$SERVICE_NAME" || return 1

    info "等待服务启动..."
    for second in {1..10}; do
        printf "\r[%-10s] %d/10s" "$(printf '#%.0s' $(seq 1 "$second"))" "$second"
        sleep 1
    done
    echo

    if systemctl is-active --quiet "$SERVICE_NAME"; then
        ok "服务已启动"
    else
        warn "服务启动失败，查看日志:"
        journalctl -u "$SERVICE_NAME" -n 10 --no-pager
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
    info "备份目录: $backup_path"
    echo
    info "===== 服务状态 ====="
    systemctl status "$SERVICE_NAME" --no-pager | head -10
}

rollback() {
    local index file source restore_failed=0
    warn "执行回滚..."

    if [[ "$start_attempted" == true ]]; then
        stop_service || warn "新服务停止失败，继续恢复文件"
    fi
    for (( index=${#updated_files[@]}-1; index>=0; index-- )); do
        file="${updated_files[index]}"
        source="$backup_path/$file"
        if [[ "$file" == configs/config.yaml ]]; then
            source="$backup_path/config.yaml"
        fi
        if [[ -e "$source" || -L "$source" ]]; then
            cp -aT --remove-destination -- "$source" "$INSTALL_DIR/$file" && continue
        else
            rm -f -- "$INSTALL_DIR/$file" && continue
        fi
        warn "文件回滚失败: $file"
        restore_failed=1
    done
    for (( index=${#created_dirs[@]}-1; index>=0; index-- )); do
        if ! rmdir -- "$INSTALL_DIR/${created_dirs[index]}"; then
            warn "无法移除更新时创建的目录: ${created_dirs[index]}"
            restore_failed=1
        fi
    done
    for (( index=${#created_acme_dirs[@]}-1; index>=0; index-- )); do
        if ! rmdir -- "${created_acme_dirs[index]}"; then
            warn "无法移除更新时创建的 ACME 目录: ${created_acme_dirs[index]}"
            restore_failed=1
        fi
    done
    if (( ${#updated_files[@]} > 0 )) && [[ -e "$backup_path/$SERVICE_NAME.service" || -L "$backup_path/$SERVICE_NAME.service" ]]; then
        if ! cp -aT --remove-destination -- "$backup_path/$SERVICE_NAME.service" "$SERVICE_FILE"; then
            warn "无法恢复服务单元"
            restore_failed=1
        fi
    fi
    if (( restore_failed != 0 )); then
        warn "文件回滚未完成，请检查备份目录: $backup_path"
        return 1
    fi
    if [[ "$service_was_active" == true ]] && { [[ "$start_attempted" == true ]] || ! systemctl is-active --quiet "$SERVICE_NAME"; }; then
        start_service || { warn "文件已回滚，但原服务启动失败"; return 1; }
    fi
    ok "回滚完成"
}

finish_update() {
    local status="$1"
    trap - EXIT
    trap '' HUP INT TERM
    if [[ "$stop_attempted" == true && "$update_succeeded" != true ]]; then
        rollback || status=1
    fi
    if [[ -n "$work_dir" ]]; then
        rm -rf -- "$work_dir"
    fi
    exit "$status"
}

main() {
    local confirm lock_fd
    info "LXDAPI 更新脚本"
    check_environment
    exec {lock_fd}< "$INSTALL_DIR" || err "无法打开安装目录"
    flock -n "$lock_fd" || err "已有更新正在执行"
    detect_arch
    check_update_paths || err "安装路径检查失败"
    check_legacy_nginx_config
    get_current_version
    get_latest_version
    read_choice confirm "确认更新 y/n" y
    if [[ ! "$confirm" =~ ^[yY]$ ]]; then
        info "已取消更新"
        return 0
    fi

    umask 077
    trap 'finish_update "$?"' EXIT
    trap 'exit 1' HUP INT TERM
    work_dir=$(mktemp -d) || err "无法创建临时目录"
    download_latest || err "下载或解包失败"
    if systemctl is-active --quiet "$SERVICE_NAME"; then
        service_was_active=true
    fi
    stop_attempted=true
    stop_service || err "停止服务失败"
    check_update_paths || err "安装路径检查失败"
    harden_permissions || err "安装目录权限加固失败"
    backup_files || err "文件备份失败"
    update_files "$work_dir/release" || err "文件更新失败"
    check_acme_config || err "检查 ACME 配置失败"
    start_attempted=true
    start_service || err "更新后的服务启动失败"
    update_succeeded=true
    show_result
}

main "$@"
