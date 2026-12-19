class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.143"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.143/dynapp-shell-agent-0.1.143-darwin-arm64.tar.gz"
      sha256 "84332ae029ff1653fec1423556c1256a78182dac250a885c1bcf5e624a1f8edb"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.143/dynapp-shell-agent-0.1.143-darwin-amd64.tar.gz"
      sha256 "7f6f02c2d236116395c2dacbac351d87e26aabc493e5b9473fd0fc3a3c9d2175"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.143/dynapp-shell-agent-0.1.143-linux-arm64.tar.gz"
      sha256 "11e76b6611cd3f2cbdbd5da1d7f36d3785dc1b6e69465c87f0eaad4abea704f2"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.143/dynapp-shell-agent-0.1.143-linux-amd64.tar.gz"
      sha256 "639358f4a76fa9940015a348527c4e1590790f74556c67eb8544ac219c8db179"
    end
  end

  def install
    # The agent loads TurboJPEG only from beside its resolved executable, so
    # both stay together in libexec.
    libexec.install "dynapp-shell-agent", OS.mac? ? "libturbojpeg.dylib" : "libturbojpeg.so"
    bin.install_symlink libexec/"dynapp-shell-agent"
    doc.install "THIRD-PARTY-NOTICES.md", "licenses"
  end

  def caveats
    <<~EOS
      Install and start the OS service with:
        dynapp-shell-agent install
        dynapp-shell-agent start
    EOS
  end

  test do
    assert_predicate bin/"dynapp-shell-agent", :executable?
    assert_match '"imageDecoder":"turbojpeg"', shell_output("#{bin}/dynapp-shell-agent --runtime-info")
  end
end
