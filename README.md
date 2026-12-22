# techo5-browser

A [TECHO5](https://github.com/HuskerMinion/techo5) add-on that runs a real browser (Chromium) full screen
on the device: YouTube's TV app, and up to five pages of your own (cameras, recipes, a dashboard as
the site draws it).

It needs TECHO5 v1.6.78 (Spot v1.4.78) or later: the add-on API's panel handoff (`panel1`), which lends
an add-on the whole screen, its touches and a sound socket, and takes them back at once, and its video
stream (`videostream1`). An older TECHO5 keeps browser 0.1.5.

Tested on every Echo Show TECHO5 runs on (Show 5 1st and 2nd gen, Show 8 1st and 2nd gen) and the
Echo Spot. YouTube plays smoothly on all of them. The Echo Dots have no screen, so it isn't offered
there.

On the Echo Show 5 2nd gen with TECHO5's Linux 6.18, YouTube plays on the device's hardware video
decoder, with TECHO5's own video controls, on a TECHO5 after v1.6.86 (v1.6.85 and v1.6.86 lack the
decoder's helper). Everywhere else the browser plays it.

## Install

From the device's setup page: **System > Add-ons > Browser > Install**.

On its first start the add-on downloads and sets up its browser runtime, only the parts its screen
uses, which takes a minute or two:

| Device | Download | On the device |
|---|---|---|
| Echo Show 5 (1st and 2nd gen on Amazon's kernel), Echo Show 8 1st gen, Echo Spot | 241 MB | 483 MB |
| Echo Show 8 2nd gen, Echo Show 5 2nd gen on TECHO5's Linux 6.18 | 317 MB | 688 MB |

While it installs it needs about 750 MB free on the first group and 1 GB on the second (1.2 GB if
it ever has to fall back to the full runtime, when Alpine has changed a package). Until it's done, its tile
page doesn't show and commands get no answer. The runtime is kept and reused; a reinstall of the
add-on fetches it again.

While the browser is open it uses about 450 MB of memory.

## Using it

Open it from the add-on's tile page (the **Add-ons** tab on the device): **YouTube**, and a button for
each page saved in the add-on's settings (on the setup page, **System > Add-ons > Browser**: up to five,
each a name and an address).

Getting back to TECHO5 always works:

- swipe down from the top edge of the screen,
- hold both volume buttons for 5 seconds,
- say the wake word,
- release it on the setup page (**System > Add-ons > Browser > Release the screen**),
- or close it by voice or from Home Assistant.

An alarm, a call or anything TECHO5 has to show takes the screen back too.

Touching a page brings up a small **Back**, **Home** and **Play/Pause** strip in the top-left corner
for 4 seconds: **Back** steps back (YouTube's own Back in its TV app), **Home** returns to the page
the browser was opened on, and **Play/Pause** toggles the playing video. You can also swipe right
from the left edge to go back.

YouTube's TV app is made for a remote, so there a swipe moves between rows and videos (as its arrow
keys would) and a tap chooses.

A Bluetooth keyboard works too, with TECHO5 v1.6.61 or later: pair it on the device (TECHO5's
Bluetooth pairing) and it types into pages, with the arrow keys and Enter moving around YouTube's TV
app. A mouse built into the keyboard moves a pointer. Tried on the Show 8 2nd gen and the Show 5 2nd
gen (on the Show 5 and the Show 8 1st gen, a keyboard that pairs over classic Bluetooth needs a boot
image with TECHO5's Bluetooth input driver; see TECHO5's docs/install.md). YouTube's TV search takes
some letters (E and H) as moves on its own on-screen keyboard rather than typing them.

Sound goes through TECHO5, so the device's volume and quiet hours apply.

## Home Assistant and voice

The add-on adds two entities to the device in Home Assistant:

- **Browser Showing**: whether the browser holds the screen.
- **Browser Page**: the title of the page it shows.

Its commands (TECHO5's `esphome.<device>_addon_command` action, `addon: techo5-browser`) are:

| Command | Arguments | Does |
|---|---|---|
| `youtube` | `search` (optional) | opens YouTube, or searches it |
| `open` | `page` (a saved page's name) or `url` | opens a page |
| `back` | | goes back one step |
| `close` | | closes the browser and gives the screen back |

For voice, copy [`homeassistant/techo5_browser.yaml`](homeassistant/techo5_browser.yaml) to
`config/packages/` and restart Home Assistant. The file's header has the details. Then say, to the
device:

- "open YouTube", "play lofi music on YouTube", "search YouTube for bluey"
- "show the cameras on the screen", "open recipes in the browser", "show the cameras page"
- "go back", "close the browser"

If you also use [techo5-youtube](https://github.com/HuskerMinion/techo5-youtube)'s Home Assistant files,
both answer "play ... on YouTube", "search YouTube for ..." and "find ... on YouTube", and the browser's
sentences win. To keep those with techo5-youtube, delete the `youtube_search` trigger from
`techo5_browser.yaml` (the file's header says where).

## How it runs

- The runtime is Chromium, cage, Xorg, Mesa and fonts from Alpine's aarch64 packages. They are
  downloaded into the add-on's data folder and checked against Alpine's signing keys. No root and no
  chroot: the programs run through the runtime's own musl loader. Every supported device has a 64-bit
  kernel, so one aarch64 runtime serves them all, whatever the device's own userspace is.
- The display is the one TECHO5 lends:
  - DRM/KMS with `cage` (Show 8 2nd gen, and Show 5 2nd gen on TECHO5's Linux 6.18), with the GPU
  - Xorg with the fbdev driver (Show 5 1st and 2nd gen on Amazon's kernel, Show 8 1st gen and Spot)
- Chromium runs with `--no-sandbox`, as the add-on's own unprivileged user: its sandbox needs user
  namespaces, which the devices' kernels don't have.
- The add-on drives the page over Chromium's debugging pipe, not a network port.
- Sound goes to TECHO5's sound socket through a small ALSA plugin, so TECHO5 sets the level.
- Caches stay off the device's flash: Chromium's cache is in memory (8 MB on the Show 8 2nd gen,
  4 MB on the others) and emptied each time, and its shader caches, metrics file and background
  downloads are off. What stays on flash is the sign-in, settings and history. One cost: Chromium
  no longer downloads its certificate revocation updates; the list it ships with is used until the
  runtime is updated.

For bench testing without TECHO5's API, flags such as `-url`, `-rotate` and `-stdin-commands` run the
session directly (`techo5-browser -h` lists them all).

## Build

`./build.sh` builds `bin/techo5-browser-arm` (GOARM=7) and `bin/techo5-browser-arm64`. Tests:
`go vet ./... && go test ./...`.

## License

MIT.
