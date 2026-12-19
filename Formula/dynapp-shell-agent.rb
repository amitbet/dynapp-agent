class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.147"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.147/dynapp-shell-agent-0.1.147-darwin-arm64.tar.gz"
      sha256 "b73896174fdc57c1a4ce9b019d0d682a9c51a03541ebdd7cda72aad43d2c1d8c"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.147/dynapp-shell-agent-0.1.147-darwin-amd64.tar.gz"
      sha256 "7dc3136967a404c1f54082735c2c182532865d6f5e47b694b448e14e723303a6"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.147/dynapp-shell-agent-0.1.147-linux-arm64.tar.gz"
      sha256 "c15f9ca19dfb0ae4b8699d7836be90038510bb58fadb63a0a8cdd080baf6e238"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.147/dynapp-shell-agent-0.1.147-linux-amd64.tar.gz"
      sha256 "32e015c8d93034627259d5450acc48c0e1362e29bf165e5840602942878c4c69"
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
