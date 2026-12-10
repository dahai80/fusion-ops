# Homebrew formula for fusion-ops — source of truth lives in the
# fusion-ops repo (packaging/homebrew/) and is copied verbatim into
# dahai80/homebrew-fusion-mlx on each release with the real sha256s.
#
# Static Go binaries (CGO_ENABLED=0) built by scripts/package-release.sh
# and attached to the GitHub release. The tarball ships five binaries:
# fusion-ops (API server), fusion-ops-job (one-shot jobs), fusion-ops-probe
# (blackbox site-health probe), fusion-broker (WSS device broker) and
# migrate (schema migrations).

class FusionOps < Formula
    desc "Fusion ops-data flywheel — ops store API, broker, probe and jobs"
    homepage "https://github.com/dahai80/fusion-ops"
    version "0.0.30"
    license "MIT"

    base_url = "https://github.com/dahai80/fusion-ops/releases/download/v#{version}"

    on_macos do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-darwin-arm64.tar.gz"
            sha256 "b9c79ebdb0205bbea4655a40a8ad13620652f058c4ecf083732f73a96b3ff6e4"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-darwin-amd64.tar.gz"
            sha256 "c4aa4ae0404a72f4cd746789d424d02a89189bdb9fdecf61fa7583e4d34ecc07"
        end
    end
    on_linux do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-linux-arm64.tar.gz"
            sha256 "ab13ae2d3ab490d95f6921c4469c041ef68feb4517ac8e69f82c5f3e9e173c0d"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-linux-amd64.tar.gz"
            sha256 "0a445ddf62eecbb30a8936470d42672e3297c8e07c7007108c8235818c144338"
        end
    end

    def install
        bin.install "fusion-ops", "fusion-ops-job", "fusion-ops-probe", "fusion-broker", "migrate"
    end

    def caveats
        <<~EOS
            Binaries installed: fusion-ops, fusion-ops-job, fusion-ops-probe,
            fusion-broker, migrate. All read FUSION_OPS_DATABASE_URL (postgres)
            and never start without it; see README + docs/operations.md:
              https://github.com/dahai80/fusion-ops#configuration
        EOS
    end

    test do
        # flag package prints usage and exits 2 on -h; proves the binary
        # runs and links correctly.
        output = shell_output("#{bin}/fusion-ops-probe -h", 2)
        assert_match "run one probe round", output
    end
end
