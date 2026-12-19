class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.140"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.140/dynapp-shell-agent-0.1.140-darwin-arm64.tar.gz"
      sha256 "915ac5c4a8bcedfddb74c301bb0f3c7a5b67d333bd55056e73cbba3b0826a17b"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.140/dynapp-shell-agent-0.1.140-darwin-amd64.tar.gz"
      sha256 "36ac81218c3482bf3f51f129d1cd71c5537f13a569ea58693644b388da02aa08"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.140/dynapp-shell-agent-0.1.140-linux-arm64.tar.gz"
      sha256 "28d63da143ee5a59900480b254ce2a7bd8572ce43b02d1c21584bedabd22d54c"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.140/dynapp-shell-agent-0.1.140-linux-amd64.tar.gz"
      sha256 "3ba98f610f0a118fc50cee4d983a38613dc4613e907f3e271b6614ba4e6cd666"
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
