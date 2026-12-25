class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.156"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.156/dynapp-shell-agent-0.1.156-darwin-arm64.tar.gz"
      sha256 "d466b442b1a899c4a6495e4b8a0ccb1a85defdfa716a927bd620207e5dc12dfe"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.156/dynapp-shell-agent-0.1.156-darwin-amd64.tar.gz"
      sha256 "d39ead56110e58cf83b77fb55d9ec94bc8d9416f88f900cbaa1979bbc38d3722"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.156/dynapp-shell-agent-0.1.156-linux-arm64.tar.gz"
      sha256 "c7ed0564714d7ef5033cf976ed00f6265aef649a691651a711bd0cbe274fcdce"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.156/dynapp-shell-agent-0.1.156-linux-amd64.tar.gz"
      sha256 "d2fc74a34f811ef80a80d3c59246e563c65971531d444a2ba1f821a629699150"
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
