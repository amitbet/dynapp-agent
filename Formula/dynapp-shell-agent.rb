class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.138"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.138/dynapp-shell-agent-0.1.138-darwin-arm64.tar.gz"
      sha256 "82d63b6284f3e2701ae057312b0da6206177a538740238eb430bbd7dcf0d5542"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.138/dynapp-shell-agent-0.1.138-darwin-amd64.tar.gz"
      sha256 "aaf1d67afc40058a531e70cb8b1a38673053c7e5b5c795e76b0d33f92f5a6438"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.138/dynapp-shell-agent-0.1.138-linux-arm64.tar.gz"
      sha256 "f3b865317e03ae9e83deeaadf23abd067fa25206b003faa32839cd14ebe58dfc"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.138/dynapp-shell-agent-0.1.138-linux-amd64.tar.gz"
      sha256 "15d98d3cdec62c770fce958349cc420df4d5ec3e99ab380885dfdb3d8d2b9b70"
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
