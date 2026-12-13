class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.126"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.126/dynapp-shell-agent-0.1.126-darwin-arm64"
      sha256 "fe9db549edb37024e5e94cb1c13e8ef00b9c9d89c2ec9c252153de3b3129640b"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.126/dynapp-shell-agent-0.1.126-darwin-amd64"
      sha256 "42d5070f23b16ae19220b904b238db0e640a96ba4406ae9dd6a0c4410a108d4a"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.126/dynapp-shell-agent-0.1.126-linux-arm64"
      sha256 "81074cce7a083f7c063fc0987ff77e4c19f743e632c37e87513710f2aad8b462"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.126/dynapp-shell-agent-0.1.126-linux-amd64"
      sha256 "cbdfd5fa17f37fc36c845bf9b9c94cdbc14ddb0fa022e06875e2ee769b706e67"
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
