class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.152"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.152/dynapp-shell-agent-0.1.152-darwin-arm64.tar.gz"
      sha256 "a10b24a43a5d4c6b9a8bce2e967a270dde97f595788ddaf069606c9c48b53b24"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.152/dynapp-shell-agent-0.1.152-darwin-amd64.tar.gz"
      sha256 "51aaa46d4eaa81b0a180c52f67146de2932f402c6984ccb054cba493f69e9f3e"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.152/dynapp-shell-agent-0.1.152-linux-arm64.tar.gz"
      sha256 "d1bae03820f3e01e7fb310e87e7ad0407434f0cf938c1c9c97da197e3cdac437"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.152/dynapp-shell-agent-0.1.152-linux-amd64.tar.gz"
      sha256 "f991510ab4ea31ea81ef204ebc0b3b4ce0ef43813194aa19fea813bd6d906896"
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
