class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.130"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.130/dynapp-shell-agent-0.1.130-darwin-arm64"
      sha256 "5f783c98d0f877a10e178e5228a716b9f014b0851cf0eff7052af399f12da90f"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.130/dynapp-shell-agent-0.1.130-darwin-amd64"
      sha256 "40f0cfd7478bde23fa6b1c5411ed64cd41364bb951fed623db4f8da634c6ad7a"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.130/dynapp-shell-agent-0.1.130-linux-arm64"
      sha256 "52f2af95201240f7e3c5a3c964b82feb9566801447e94527207b2c48eb334316"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.130/dynapp-shell-agent-0.1.130-linux-amd64"
      sha256 "580bbc094457e2146809dae49e87fcd4db3a594ad4ef08a69e0ad91113f1e1a6"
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
