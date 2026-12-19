class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.144"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.144/dynapp-shell-agent-0.1.144-darwin-arm64.tar.gz"
      sha256 "9faa644f763751550ee7a945b22b2231c435d726e457919400de366b650d458f"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.144/dynapp-shell-agent-0.1.144-darwin-amd64.tar.gz"
      sha256 "39db675a3619b86ac9243846ab6d49b2adc6cb6ea42f22525be60677c9940ee2"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.144/dynapp-shell-agent-0.1.144-linux-arm64.tar.gz"
      sha256 "dd127ebcbf35202259026cf05b10ae16ac4b07bf9fb0cdb6967388d97e4a06b1"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.144/dynapp-shell-agent-0.1.144-linux-amd64.tar.gz"
      sha256 "707631d38a9e506a6902dafa4ab6f10dd5c72280851a5397480391ac60ae2df0"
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
