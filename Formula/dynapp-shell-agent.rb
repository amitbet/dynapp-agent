class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.157"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.157/dynapp-shell-agent-0.1.157-darwin-arm64.tar.gz"
      sha256 "afcde28216f3cc78d07825827e7ec0c23700493b8c8b80b35d0f165a9613a4ab"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.157/dynapp-shell-agent-0.1.157-darwin-amd64.tar.gz"
      sha256 "9508f8d0fb776b7c19c393a481f35b15d365fdd7e2a27433a4c00aaf7fb3df97"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.157/dynapp-shell-agent-0.1.157-linux-arm64.tar.gz"
      sha256 "66bf1d0ffba97d354ca95b6f1f7265de48e999c183e79676dc69835b0070e84a"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.157/dynapp-shell-agent-0.1.157-linux-amd64.tar.gz"
      sha256 "f6960870cf3a8fb3d4e8b4b49d2528110c085ab27cd6b30e4782babd0779b911"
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
