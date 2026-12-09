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
    version "0.0.28"
    license "MIT"

    base_url = "https://github.com/dahai80/fusion-ops/releases/download/v#{version}"

    on_macos do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-darwin-arm64.tar.gz"
            sha256 "dc1be43eaf63d89f6281062d39e34e06d128ec771016de8657e8e42c194bca3b"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-darwin-amd64.tar.gz"
            sha256 "3e206a660e8dab911da38cf718a83165561bf6026b9bf65d91605827d8376919"
        end
    end
    on_linux do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-linux-arm64.tar.gz"
            sha256 "7e9a04b679d6ad46c4c28ac71d3d237c7681e3106fdd97bf83e033356475a2fb"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-linux-amd64.tar.gz"
            sha256 "c7672904dad5f6bce9491928e221d23a000a90c050913428d73639222fb71d2a"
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
