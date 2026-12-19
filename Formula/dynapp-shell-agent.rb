class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.139"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.139/dynapp-shell-agent-0.1.139-darwin-arm64.tar.gz"
      sha256 "96b31679ad397cf8b4a5cbea71d7ed177aa363c3eed80f1368896a6a8144ca9a"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.139/dynapp-shell-agent-0.1.139-darwin-amd64.tar.gz"
      sha256 "8f3820998a7310f021b53e3afdc7cfe32222bcaeab184f4e603a990361519caf"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.139/dynapp-shell-agent-0.1.139-linux-arm64.tar.gz"
      sha256 "1724103fa5bc4ee79b9308047a0c74648d7ddd882bb14057ad1394bd528ca7b7"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.139/dynapp-shell-agent-0.1.139-linux-amd64.tar.gz"
      sha256 "6d11d1eea277888c95a928ba9e88ecaac3f85f9b1e2cd01508e72de76b212374"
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
