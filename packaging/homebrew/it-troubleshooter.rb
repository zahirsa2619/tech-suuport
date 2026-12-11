# Homebrew formula for the Offline IT Operations Command Center (Linux/linuxbrew).
#
# The GitHub Actions release job uploads a single static Linux binary
# (`IT_Troubleshooter`) and a Windows portable exe as release assets; there is no
# macOS binary, so this formula is Linux-only.
#
# This in-repo copy keeps a zeroed placeholder because the real checksum is not
# knowable until the release binary is built. The release job stamps the actual
# sha256 into a copy of this file and attaches it as the `it-troubleshooter.rb`
# release asset, which is the install-ready manifest. If you mirror this formula
# into your own tap, replace `sha256` with the real checksum of the matching
# `IT_Troubleshooter` asset:
#   curl -L -o IT_Troubleshooter https://github.com/zahirsa2619/tech-suuport/releases/download/v24.0/IT_Troubleshooter
#   shasum -a 256 IT_Troubleshooter

class ItTroubleshooter < Formula
  desc "Offline IT Operations Command Center (triage, field dispatch, ticketing)"
  homepage "https://github.com/zahirsa2619/tech-suuport"
  url "https://github.com/zahirsa2619/tech-suuport/releases/download/v24.0/IT_Troubleshooter"
  version "24.0"
  sha256 "0000000000000000000000000000000000000000000000000000000000000000"

  depends_on :linux

  def install
    bin.install "IT_Troubleshooter" => "it-troubleshooter"
  end

  service do
    run [opt_bin/"it-troubleshooter"]
    keep_alive true
    environment_variables PORT: "8080"
  end

  test do
    assert_predicate bin/"it-troubleshooter", :exist?
  end
end