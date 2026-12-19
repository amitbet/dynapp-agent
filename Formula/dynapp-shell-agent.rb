class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.148"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.148/dynapp-shell-agent-0.1.148-darwin-arm64.tar.gz"
      sha256 "9a863f64b934bc35d1d0478aed25357a23142c6dcbd9ad2d84d22bb7c0e2ed6d"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.148/dynapp-shell-agent-0.1.148-darwin-amd64.tar.gz"
      sha256 "9781de2faeafe77cb0cb7b88edeaa220295962eb6c51c802a2d2fb81284432c0"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.148/dynapp-shell-agent-0.1.148-linux-arm64.tar.gz"
      sha256 "ed1f879ef4ce43a1d8070df6b987c41e61be16a00371a0b50b0a64bdb46631bb"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.148/dynapp-shell-agent-0.1.148-linux-amd64.tar.gz"
      sha256 "2e2d7e68841fbaf1f35897bfb43c089b7d8e8d0421b061bbd36d1d1745f2b83f"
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
