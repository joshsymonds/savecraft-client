#!/usr/bin/env bash
# Link resources only for this build. Never overwrite a pre-existing object.
set -euo pipefail
export GOEXPERIMENT=jsonv2
mkdir -p dist
case $1 in
    version)
        [[ $2 =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
        cat >dist/version.rc <<RC
1 VERSIONINFO
FILEVERSION ${2//./,},0
PRODUCTVERSION ${2//./,},0
FILEOS 0x40004
FILETYPE 1
BEGIN
    BLOCK "StringFileInfo"
    BEGIN
        BLOCK "040904B0"
        BEGIN
            VALUE "FileVersion", "$2.0"
            VALUE "ProductVersion", "$2.0"
        END
    END
    BLOCK "VarFileInfo"
    BEGIN
        VALUE "Translation", 0x409, 1200
    END
END
RC
        ;;
    setup)
        [[ $2 == savecraft || $2 == savecraft-staging ]]
        cat >dist/setup.rc <<RC
1 24 "install/windows/setup.manifest"
1 RCDATA "dist/$2.msi"
RC
        ;;
    *) exit 1 ;;
esac
MSYS2_ARG_CONV_EXCL="*" llvm-rc /no-preprocess /N /fo "dist/$1.res" "dist/$1.rc"
# The Windows LLVM distribution may omit llvm-cvtres. Use the x64
# Microsoft SDK tool in that case. Both produce COFF for the Go linker.
cvtres=llvm-cvtres
if ! command -v "$cvtres" >/dev/null && [[ ${OS:-} == Windows_NT ]]; then
    vswhere="/c/Program Files (x86)/Microsoft Visual Studio/Installer/vswhere.exe"
    tool=$("$vswhere" -latest -products '*' -find 'VC\Tools\MSVC\*\bin\Hostx64\x64\cvtres.exe' | tr -d '\r' | sort -V | tail -1)
    [[ -n "$tool" ]] || {
        echo "No x64 resource converter found" >&2
        exit 1
    }
    cvtres=$(cygpath -u "$tool")
fi
MSYS2_ARG_CONV_EXCL="*" "$cvtres" /machine:x64 "/out:dist/$1.syso" "dist/$1.res"

if [[ $1 == version ]]; then
    daemon=cmd/savecraftd/version_windows_amd64.syso
    tray=cmd/savecraft-tray/version_windows_amd64.syso
    ln dist/version.syso "$daemon"
    trap 'rm -f "$daemon"' EXIT
    ln dist/version.syso "$tray"
    trap 'rm -f "$daemon" "$tray"' EXIT
    if [[ ${OS:-} == Windows_NT && -z ${SAVECRAFT_MSI_LAYOUT:-} ]]; then
        SAVECRAFT_MSI_LAYOUT=$(bash install/windows/layout.sh)
        export SAVECRAFT_MSI_LAYOUT
    fi
    just build-daemon windows amd64 "$3" "$4" "$5" "$6" "$7" "$8"
    just build-tray windows amd64 "$6" "$7" "$8" "$3"
else
    setup=install/windows/setup/setup_windows_amd64.syso
    ln dist/setup.syso "$setup"
    trap 'rm -f "$setup"' EXIT
    GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-s -w -H=windowsgui -X main.app=$2" -o "dist/$2-setup.exe" ./install/windows/setup/
fi
