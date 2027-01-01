class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.161"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.161/dynapp-shell-agent-0.1.161-darwin-arm64.tar.gz"
      sha256 "19d922a1bfa1e363e9eca82f3d82bdf262490855337b044fa645f4b7a9608be1"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.161/dynapp-shell-agent-0.1.161-darwin-amd64.tar.gz"
      sha256 "02df4313bbe2991d7da3fa2bfb4802e4e9e4c80788955f8ef095fb36c7391e55"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.161/dynapp-shell-agent-0.1.161-linux-arm64.tar.gz"
      sha256 "f5de5301e9d01a08c491228cf637069ea529607ee88174cbc05e36c6672e3fc2"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.161/dynapp-shell-agent-0.1.161-linux-amd64.tar.gz"
      sha256 "ac9081d3b493670787e80c0e80d9da40e73f09c3e6af9ea7b41e23154e82ad73"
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
