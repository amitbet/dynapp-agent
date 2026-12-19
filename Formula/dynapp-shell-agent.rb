class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.142"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.142/dynapp-shell-agent-0.1.142-darwin-arm64.tar.gz"
      sha256 "973925e2cb9afa74284599b4bc82f081e3bdd4a657f8f5677203b07c72a13190"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.142/dynapp-shell-agent-0.1.142-darwin-amd64.tar.gz"
      sha256 "530f13d8ca2ff3f26ceb92205aaf4dc01c60a2775b093e6fd8349d0256cee4d2"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.142/dynapp-shell-agent-0.1.142-linux-arm64.tar.gz"
      sha256 "178f8f6ce5b9e0828ce6f280d51c000f2050bf6c174063cb3dfc71b7076368ec"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.142/dynapp-shell-agent-0.1.142-linux-amd64.tar.gz"
      sha256 "5fc80b51c8f66349771364b183a7dba5c309a0c003103ebc5654fa91416eaacf"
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
