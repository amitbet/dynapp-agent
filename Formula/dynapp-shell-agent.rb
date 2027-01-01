class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.159"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.159/dynapp-shell-agent-0.1.159-darwin-arm64.tar.gz"
      sha256 "e6d2e6c4ab8a89bdb1bb6fc230ab6c320c76f6c7c09a8996d0a08a8009d8d295"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.159/dynapp-shell-agent-0.1.159-darwin-amd64.tar.gz"
      sha256 "1adda2ac0768c7d9562aaf83946cd543066bf46e3c4df74ffd62fd34f80dc6a8"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.159/dynapp-shell-agent-0.1.159-linux-arm64.tar.gz"
      sha256 "143065955b7ada27daedc0a844f5eaa2812a2a11b492a18eb3f40ccc9aa3df3a"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.159/dynapp-shell-agent-0.1.159-linux-amd64.tar.gz"
      sha256 "f3a0225b8dc78029982c4a4e73c13085b292cc772d69278ad040361b4b85dcab"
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
