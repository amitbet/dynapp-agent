class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.145"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.145/dynapp-shell-agent-0.1.145-darwin-arm64.tar.gz"
      sha256 "620abbf7fd324d8e975b3c8ee41e477872e6a298645fa6fd9f6463b383e7031d"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.145/dynapp-shell-agent-0.1.145-darwin-amd64.tar.gz"
      sha256 "c153c012fc97f5799c099f2a59a7ed6cd93ebc44beec88ceb766f936254e7486"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.145/dynapp-shell-agent-0.1.145-linux-arm64.tar.gz"
      sha256 "d174f7ff9fd38a25da964fd985221b3ab95d108f6d41f898d07aec91d2b1c71d"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.145/dynapp-shell-agent-0.1.145-linux-amd64.tar.gz"
      sha256 "e08ec6d2f3563ba878f8159cd17056321a7c0742f9355e618b92c8927e67b978"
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
