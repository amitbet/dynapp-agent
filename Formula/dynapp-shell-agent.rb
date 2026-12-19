class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.149"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.149/dynapp-shell-agent-0.1.149-darwin-arm64.tar.gz"
      sha256 "971094c1c925f11e79b5a999a909e5563e583d2981dc813348612eeafa6895dd"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.149/dynapp-shell-agent-0.1.149-darwin-amd64.tar.gz"
      sha256 "dc531a13de0cdcf4b473b2555512889dffeafcde1493d2b4b1754fc8b1df4b1c"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.149/dynapp-shell-agent-0.1.149-linux-arm64.tar.gz"
      sha256 "c48b834b88dcd201373c85e27cf3080bf5a24b158b22cf33822f813e4df682e5"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.149/dynapp-shell-agent-0.1.149-linux-amd64.tar.gz"
      sha256 "557115389f11587d0966877a54d49b1a77d5ddc2f1cf7fa8c0cece7ba8bb802a"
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
