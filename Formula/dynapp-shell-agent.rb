class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.155"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.155/dynapp-shell-agent-0.1.155-darwin-arm64.tar.gz"
      sha256 "a5eba8ef55b48c12337b78da098819d844ae208748b6e79ce0ebe32f731ec708"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.155/dynapp-shell-agent-0.1.155-darwin-amd64.tar.gz"
      sha256 "c3bdcc53b1fa51db40d5d5c30a2bf2ae6e5778122ff43625ac6f9f462d732b01"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.155/dynapp-shell-agent-0.1.155-linux-arm64.tar.gz"
      sha256 "f6533ff22b5fcf50803586f1f5d9807f33eb900f11f5bddd230907e6c89d54e6"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.155/dynapp-shell-agent-0.1.155-linux-amd64.tar.gz"
      sha256 "22c8d852dda12ecf8f722cb5788dbcf6a768ec3d6dbc30366692e9dd24477804"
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
