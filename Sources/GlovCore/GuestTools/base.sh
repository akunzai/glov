# title: gh, glab and mise
# hosts: archive.ubuntu.com security.ubuntu.com ports.ubuntu.com deb.debian.org security.debian.org github.com release-assets.githubusercontent.com objects.githubusercontent.com
# Run by `glov vm harness install` as the guest user, with the hosts above allowed while it runs. Installs only what is
# missing, so it can run again.
set -eu

missing=
for tool in gh glab; do command -v "$tool" >/dev/null || missing="$missing $tool"; done
if [ -n "$missing" ]; then
    sudo apt-get -q -o DPkg::Lock::Timeout=300 update
    # shellcheck disable=SC2086 # a list of package names
    sudo DEBIAN_FRONTEND=noninteractive apt-get -q -y -o DPkg::Lock::Timeout=300 install --no-install-recommends $missing
fi

# mise takes a token from gh's hosts.yml for its own downloads. In a glov VM that is the git sign-in, which the egress
# proxy refuses for any repository the VM was not given, public ones included: download anonymously instead.
# The versions host and the update check are more hosts to allow; mise works without them, but retries for seconds.
# https://mise.jdx.dev/configuration/settings.html
if [ ! -e /etc/mise/config.toml ]; then
    sudo mkdir -p /etc/mise
    printf '[settings]\nuse_versions_host = false\ndisable_update_warning = true\ngithub.gh_cli_tokens = false\n' | sudo tee /etc/mise/config.toml >/dev/null
fi

if ! command -v mise >/dev/null; then
    case $(uname -m) in
    aarch64) arch=arm64 ;;
    x86_64) arch=x64 ;;
    *) echo "mise: no build for $(uname -m)" >&2; exit 1 ;;
    esac
    # The latest release's page redirects to its tag, which names the files; the API would count against a rate limit.
    latest=$(curl -fsS -o /dev/null -w '%{redirect_url}' https://github.com/jdx/mise/releases/latest)
    version=${latest##*/}
    case $version in v[0-9]*) ;; *) echo "mise: no version in \"$latest\"" >&2; exit 1 ;; esac
    file=mise-$version-linux-$arch
    dir=$(mktemp -d)
    trap 'rm -rf "$dir"' EXIT
    cd "$dir"
    curl -fsSL --remote-name-all "https://github.com/jdx/mise/releases/download/$version/{$file,SHASUMS256.txt}"
    awk -v f="$file" '{ n = $2; sub(/^\*?(\.\/)?/, "", n) } n == f { print $1 "  " f }' SHASUMS256.txt >sum
    [ -s sum ] || { echo "mise: no checksum for $file" >&2; exit 1; }
    sha256sum -c sum
    sudo install -m 0755 "$file" /usr/local/bin/mise
fi

gh --version
glab --version
mise --version
