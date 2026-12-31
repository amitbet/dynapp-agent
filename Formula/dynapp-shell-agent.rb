class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.158"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.158/dynapp-shell-agent-0.1.158-darwin-arm64.tar.gz"
      sha256 "98149db99e0d6282add92d4d3fd0d2a2a5a7e3b8f65c7af35c78fe6cba046da1"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.158/dynapp-shell-agent-0.1.158-darwin-amd64.tar.gz"
      sha256 "0664cc6a4da0b173be8126fac35e8547d79e29a9edb5653e90765e7a9ebf73f9"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.158/dynapp-shell-agent-0.1.158-linux-arm64.tar.gz"
      sha256 "5929f8d9d4e262fd9678df79045b62ede3cba621d8ba10278eb0edd9a5d414cc"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.158/dynapp-shell-agent-0.1.158-linux-amd64.tar.gz"
      sha256 "e4ce1fe8cc367e0c3c6405f13839b947b2f2f7c8d55e8095090f09c0ff270ba1"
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
