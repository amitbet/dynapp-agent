class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.124"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.124/dynapp-shell-agent-0.1.124-darwin-arm64"
      sha256 "857b6d720d7b91c4efee31a4dd6d8eddad2f428ed31590705e99dab278a40ad6"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.124/dynapp-shell-agent-0.1.124-darwin-amd64"
      sha256 "b234cd3f0fa05d86ce72719aebdf2bf871c9b4c0d74245d7fce1e92e89a2d7ff"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.124/dynapp-shell-agent-0.1.124-linux-arm64"
      sha256 "5be04296de7571c77f8b64598e071c9f1bbae1bfbb4fec9d75d5607f5f1294db"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.124/dynapp-shell-agent-0.1.124-linux-amd64"
      sha256 "a8c3c4b59c5b894f384d6dd4884476847ea26e99662435ce65f880a9b1988d45"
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
