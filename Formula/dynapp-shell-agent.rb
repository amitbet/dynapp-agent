class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.154"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.154/dynapp-shell-agent-0.1.154-darwin-arm64.tar.gz"
      sha256 "0107620662264f9dadab57a043016cbffffb0defc1ede8d19fb6fb52bcc5e3a2"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.154/dynapp-shell-agent-0.1.154-darwin-amd64.tar.gz"
      sha256 "beb93c64268694f41ea371d32c1d645718ec5177b0e0e6bef8a5dc15e2d3f675"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.154/dynapp-shell-agent-0.1.154-linux-arm64.tar.gz"
      sha256 "88df347d93fb91810ef3dd9763bfb00cff5860bb44dbe0513e6116320432f732"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.154/dynapp-shell-agent-0.1.154-linux-amd64.tar.gz"
      sha256 "093e1e6f1affac165e2090dd68fd275c3207b61590246cd7aba592e073ed27a6"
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
