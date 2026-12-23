#!/usr/bin/env bash
# 逐个生成 skins/ 下各皮肤的素材和预览图，补上默认皮肤的状态栏图标，打包成 .bpsm 放到 dist/。
set -euo pipefail

readonly DEFAULT_SKIN_PACKAGE="/Library/Input Methods/BaiduIM.app/Contents/Resources/skinRes/默认皮肤.bpsm"

# 状态栏沿用百度自己的图标，打包时现取，不放进源码目录。
readonly STATUSBAR_FILES=(
    "statusbar.ini" "bg_statusbar*.png" "logo.png"
    "chinese_*.png" "english_*.png" "capslock_*.png"
    "cn_punctuation_*.png" "en_punctuation_*.png"
    "full_*.png" "half_*.png" "setting_*.png" "ai_write_*.png"
)

build_skin() {
    local source_dir="$1"
    local dist_dir="$2"
    local theme
    theme="$(basename "${source_dir}")"
    local skin_name
    skin_name="$(sed -n 's/^NAME = //p' "${source_dir}/global.ini" | tr -d '\r')"
    local stage_dir="${work_dir}/${theme}"
    mkdir "${stage_dir}"

    cp "${source_dir}"/*.ini "${stage_dir}/"
    unzip -q -j "${DEFAULT_SKIN_PACKAGE}" "${STATUSBAR_FILES[@]}" -d "${stage_dir}"
    "${work_dir}/render-skin" "${theme}" "${stage_dir}"
    "${work_dir}/render-preview" "${stage_dir}" "${stage_dir}/preview.png"
    cp "${stage_dir}/preview.png" "${stage_dir}/shareview.png"
    cp "${stage_dir}/preview.png" "${dist_dir}/${skin_name}.png"

    local package="${dist_dir}/${skin_name}.bpsm"
    rm -f "${package}"
    (cd "${stage_dir}" && zip -q -X "${package}" ./*)
    echo "built: ${package}"
}

main() {
    local project_dir
    project_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
    local dist_dir="${project_dir}/dist"
    mkdir -p "${dist_dir}"

    work_dir="$(mktemp -d)"
    trap 'rm -rf "${work_dir:?}"' EXIT

    swiftc -O "${project_dir}/render-skin.swift" -o "${work_dir}/render-skin" &
    local skin_build_pid=$!
    swiftc -O "${project_dir}/render-preview.swift" -o "${work_dir}/render-preview"
    wait "${skin_build_pid}"

    local source_dir
    for source_dir in "${project_dir}"/skins/*/; do
        build_skin "${source_dir%/}" "${dist_dir}"
    done
}

main "$@"
