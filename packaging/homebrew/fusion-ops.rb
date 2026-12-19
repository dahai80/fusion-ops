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
    version "0.0.33"
    license "MIT"

    base_url = "https://github.com/dahai80/fusion-ops/releases/download/v#{version}"

    on_macos do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-darwin-arm64.tar.gz"
            sha256 "b8a0b86c2039a4f995c0e347079edf67df650eafabc4d223138439e75335dcf1"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-darwin-amd64.tar.gz"
            sha256 "4441f391e27f53e060a40d8a907ee0b8fb97308b3f490e1d77ae833f286d217b"
        end
    end
    on_linux do
        on_arm do
            url "#{base_url}/fusion-ops-v#{version}-linux-arm64.tar.gz"
            sha256 "1f474428832e728fb5479c8ff683ef85c3c8abb8eeeafed300578b2c14bb4fea"
        end
        on_intel do
            url "#{base_url}/fusion-ops-v#{version}-linux-amd64.tar.gz"
            sha256 "7c1c7aec6744f6a7849e6e2d52d5531c1629ae8c923a3bf5e95ed9aa8bba99f0"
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
