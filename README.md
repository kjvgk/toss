# Toss

Send photos, files, links and text between a Windows PC, iPhone and iPad over your own Wi-Fi.
`Toss.exe` runs on the PC. The iPhone and iPad use it in Safari, with nothing to install.

## Set up
1. Download [Toss.exe](https://github.com/kjvgk/toss/raw/main/Toss.exe) (or [Toss.zip](https://github.com/kjvgk/toss/raw/main/Toss.zip) if your browser blocks it, then **Extract All**). Put `Toss.exe` somewhere permanent and open it. If Windows says "Windows protected your PC", choose **More info**, then **Run anyway** (the app isn't code-signed).
2. When Windows Firewall asks, choose **Allow**.
3. Scan the QR code with the iPhone and iPad cameras. Keep all devices on the same Wi-Fi.
4. Optional: **Devices > Start with Windows**.

If a phone can't load the page: **Devices > The page won't load > Allow through firewall**.

## Good to know
- Files sent to the PC are saved in `Downloads\Toss`, even when the Toss window is closed.
- Files sent to an iPhone or iPad wait on the PC for up to 3 days, until you open Toss there.
- iPhone to iPad transfers also go through the PC, so it has to be on and awake.
- iOS pauses Safari in the background. Keep the page open while sending; it continues when you return.
- Traffic stays on your network but isn't encrypted (plain HTTP). Use it on Wi-Fi you trust.
- A Home Screen icon keeps its own sign-in, so it asks for the six-digit code once.

## Build
Needs Go.

    go test ./...
    GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o Toss.exe .

The interface font is Bricolage Grotesque (license in `web/font-LICENSE.txt`).
