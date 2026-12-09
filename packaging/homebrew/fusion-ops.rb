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
    version "0.0.29"
    license "MIT"

    base_url = "https://github.com/dahai80/fusion-ops/releases/download/v#{version}"

    on_macos do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-darwin-arm64.tar.gz"
            sha256 "be593be3925e3ff493b9d594f65602f676eda2eb12c33a0c3c3e5342f481a3ab"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-darwin-amd64.tar.gz"
            sha256 "8623748c023a3fc0e4591e5653a1d0e6140bda322269ade3fe1af329ae997a51"
        end
    end
    on_linux do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-linux-arm64.tar.gz"
            sha256 "58673aec2af5525589745403bb96f5395583ca50edbc347905d3b1f366a83d14"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-linux-amd64.tar.gz"
            sha256 "8d61a2e3abd17fe7599db1286799b06c23c7d7f5c6b6b82be4059d3836dd9df1"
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
