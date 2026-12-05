#!/bin/bash

set -e

build_version="${1:-${LXDAPI_VERSION:-dev}}"
if [[ ! "$build_version" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ || "$build_version" == *..* ]]; then
    printf '%s\n' '版本号包含无效字符' >&2
    exit 1
fi
link_flags="-s -w -X lxdapi/pkg/system.VERSION=$build_version"

echo "开始编译 lxdapi..."

if ! command -v go &> /dev/null; then
    echo "错误: 未找到 Go 编译器"
    exit 1
fi

echo "Go 版本: $(go version)"

echo "清理旧文件..."
rm -f lxdapi-amd64 lxdapi-arm64

echo "下载依赖..."
go mod tidy
go mod download

echo ""
echo "准备嵌入式资源..."
trap 'rm -rf cmd/lxdapi/templates cmd/lxdapi/static' EXIT
rm -rf cmd/lxdapi/templates cmd/lxdapi/static
cp -r ../lxdweb/templates cmd/lxdapi/
cp -r ../lxdweb/static cmd/lxdapi/
echo "[正确] 资源文件已准备"

echo ""
echo "编译 linux/amd64..."
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$link_flags" -o lxdapi-amd64 ./cmd/lxdapi
echo "[正确] lxdapi-amd64 编译完成"

echo ""
echo "编译 linux/arm64..."
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="$link_flags" -o lxdapi-arm64 ./cmd/lxdapi
echo "[正确] lxdapi-arm64 编译完成"

echo ""
echo "编译完成！"
ls -lh lxdapi-* | awk '{print $9 " (" $5 ")"}'

echo ""
echo "清理临时文件..."
rm -rf cmd/lxdapi/templates cmd/lxdapi/static
trap - EXIT
echo "[正确] 临时文件已清理"

echo ""
echo "开始打包..."

rm -rf release
mkdir -p release

pack_arch() (
    local arch="$1"
    local package="lxdapi-$arch"
    local package_dir="release/$package"
    local archive="lxdapi-linux-$arch.tar.gz"
    local firewall_dir="$package_dir/plugins/opengfw"
    local nginx_dir="$package_dir/plugins/nginx"
    local firewall_binary="OpenGFW-linux-$arch"
    local script

    echo "打包 $arch 版本..."
    mkdir -p "$firewall_dir/bin" "$firewall_dir/data" "$nginx_dir/conf/sites" "$nginx_dir/ssl"
    cp "$package" "$package_dir/"
    cp -r configs "$package_dir/"
    cp "plugins/opengfw/bin/$firewall_binary" "$firewall_dir/bin/"
    cp plugins/opengfw/data/*.dat "$firewall_dir/data/"
    chmod +x "$firewall_dir/bin/$firewall_binary"

    shopt -s nullglob
    cp plugins/nginx/*.tmpl plugins/nginx/*.md plugins/nginx/*.sh "$nginx_dir/"
    for script in "$nginx_dir"/*.sh; do
        chmod +x "$script"
    done

    tar --numeric-owner --owner=0 --group=0 -czf "release/$archive" -C release "$package"
    rm -rf "$package_dir"
    echo "[正确] $archive 打包完成"
)

pack_arch amd64
pack_arch arm64

echo ""
echo "所有文件已打包到 release 目录："
ls -lh release/*.tar.gz | awk '{print $9 " (" $5 ")"}'

(
    cd release
    sha256sum -- *.tar.gz > sha256sums.txt
    cat sha256sums.txt
)
