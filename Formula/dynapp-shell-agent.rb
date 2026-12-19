class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.146"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.146/dynapp-shell-agent-0.1.146-darwin-arm64.tar.gz"
      sha256 "a8b861296b47b03889ddde196760cd56c7f9a872ecf8bd969fbcc66316e92a59"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.146/dynapp-shell-agent-0.1.146-darwin-amd64.tar.gz"
      sha256 "88a9a26e4a0927437071b47c52c9f62aea2a2e117d90bb71940aa9d246994678"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.146/dynapp-shell-agent-0.1.146-linux-arm64.tar.gz"
      sha256 "df79d9d7c2abda4c80d519b1332ee2f86294c262e6abedb0fa63908b4e2961f8"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.146/dynapp-shell-agent-0.1.146-linux-amd64.tar.gz"
      sha256 "113162bee7e1210f6f93130478eee1ab143a1cba3afdcc480b266abfc68f4892"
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
