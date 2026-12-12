class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.123"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.123/dynapp-shell-agent-0.1.123-darwin-arm64"
      sha256 "e8db1d7b0ff8894e6bc0e2957b4d0073b82ac0fa783551f43ca75e1575579efd"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.123/dynapp-shell-agent-0.1.123-darwin-amd64"
      sha256 "80b034c7056f28a0effc9026bbf27a19174d1bba4cd9370d229948fc6a811531"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.123/dynapp-shell-agent-0.1.123-linux-arm64"
      sha256 "84c69d34d6dd3e00dcfddd3e411035b8529acc0f93c5fd9fc5e7fe8d80504bcf"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.123/dynapp-shell-agent-0.1.123-linux-amd64"
      sha256 "fab7140692c5fd24707b3541a0d68d323ee87d9657f7801b5495e6bf8541e3e3"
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
