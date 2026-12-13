class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.127"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.127/dynapp-shell-agent-0.1.127-darwin-arm64"
      sha256 "fce53ac786f2ae8fbcdbf7032971a43f74bf0f46b6f071c21dcb241c25e8f414"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.127/dynapp-shell-agent-0.1.127-darwin-amd64"
      sha256 "5f6f026b718a8f0b2887216741655bae4b67ac6b6b9cd01d437efdacbd34abd2"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.127/dynapp-shell-agent-0.1.127-linux-arm64"
      sha256 "4f8a0b36ebf61174faaff677800b387570092a6e72e0aed71ec7a771e8d86785"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.127/dynapp-shell-agent-0.1.127-linux-amd64"
      sha256 "63e3aac9b9e726f4750784b1feb03ce3fc078f25809b216fac498daf9c360dad"
    end
  end

  def install
    bin.install Dir["dynapp-shell-agent*"].first => "dynapp-shell-agent"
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
  end
end
