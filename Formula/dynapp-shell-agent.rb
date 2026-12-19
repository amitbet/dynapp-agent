class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.150"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.150/dynapp-shell-agent-0.1.150-darwin-arm64.tar.gz"
      sha256 "867b6320a9d5d3806323f0ea70d3dde367d969bc8f50a3981121e7ead6c4d04d"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.150/dynapp-shell-agent-0.1.150-darwin-amd64.tar.gz"
      sha256 "6f160e07672277a0740766235dbe430939a70f4c86667ddd4eccbe56d82080a7"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.150/dynapp-shell-agent-0.1.150-linux-arm64.tar.gz"
      sha256 "1b0e286487a5f109a46adee0f13f04cf9d2aebf042ea23594eb8ec6848ad8054"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.150/dynapp-shell-agent-0.1.150-linux-amd64.tar.gz"
      sha256 "bcc6b13561a37f7b4041d5893a38126f94a2a30a1a01c221889b344421091bf4"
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
