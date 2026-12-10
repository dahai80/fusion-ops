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
    version "0.0.31"
    license "MIT"

    base_url = "https://github.com/dahai80/fusion-ops/releases/download/v#{version}"

    on_macos do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-darwin-arm64.tar.gz"
            sha256 "42f8165eff362cbaa83c27241880eb611434b4887725cc6e5c94aaaad3421b27"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-darwin-amd64.tar.gz"
            sha256 "e7331a25a19fe2bb23d80bdfc057d8b343b107ec26ea9893d728553b7be838cc"
        end
    end
    on_linux do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-linux-arm64.tar.gz"
            sha256 "4b906feeabc699e297cf136ed9f78d7f9ce972b9cc274bb70b06b930d58c745f"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-linux-amd64.tar.gz"
            sha256 "5c4e6da24844ec696134a66c98b61550210eeca9d0547e5ccf2aed82765eabf6"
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
