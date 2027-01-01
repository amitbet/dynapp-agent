class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.160"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.160/dynapp-shell-agent-0.1.160-darwin-arm64.tar.gz"
      sha256 "c083bef70ca773ca17ee7fcfa85607eff751b035c1f58cb5032009138e956ce1"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.160/dynapp-shell-agent-0.1.160-darwin-amd64.tar.gz"
      sha256 "9cea53770b0766552784a6bcf41f9899f3b7fc9ff8410d2bbefafa92e42d99ce"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.160/dynapp-shell-agent-0.1.160-linux-arm64.tar.gz"
      sha256 "5be2ae7805b6e135df8139ccbe7160b3551c57c1ada760786907ede98c686617"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.160/dynapp-shell-agent-0.1.160-linux-amd64.tar.gz"
      sha256 "e327e081ffa50d748e5b1150d550facc98ce9b2e8bbd2c02dd70d6f1c57efd46"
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
