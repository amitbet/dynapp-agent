class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.151"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.151/dynapp-shell-agent-0.1.151-darwin-arm64.tar.gz"
      sha256 "df79fd3e3c75eda8546ffec277afaab2ce61e093c91cbd86fdc0168074347cc4"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.151/dynapp-shell-agent-0.1.151-darwin-amd64.tar.gz"
      sha256 "1163c02ddc40a96312165d235f9fab32977c5e91b6d2b2aa5eac7dd7610e93c9"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.151/dynapp-shell-agent-0.1.151-linux-arm64.tar.gz"
      sha256 "124484823f97328185391db61049689d0c9b8a8e2044a1fe9ac9d3989932d9aa"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.151/dynapp-shell-agent-0.1.151-linux-amd64.tar.gz"
      sha256 "8ab1275481eadb924626e30c7b6381678a7f2c897533b093a0f52e9db7520f01"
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
