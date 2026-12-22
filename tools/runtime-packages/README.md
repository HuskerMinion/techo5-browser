# runtime-packages

How `internal/runtime/packages_board.go` is made: which Alpine packages each board's browser
session keeps, so a board downloads only those.

1. Download Alpine's `APKINDEX` for `main` and `community` (v3.24, aarch64), and with
   `closure.py` work out every package the full install pulls in (`Packages` and all they depend on).
2. Download those `.apk` files and unpack them all into one root.
3. Run `go run keep.go <root> drm` and `... fbdev`: the trim's rules (`internal/runtime/trim.go`) for
   each display path, printing the programs and libraries the session keeps. `MISSING=1` instead
   lists any library a kept file links that the root lacks (there must be none).
4. A package is in a board's list if one of its kept files is, or if it holds only data the trim
   keeps (fonts, keyboard maps). The fbdev boards skip Xorg's GPU driver, glamor and GLX (the session
   runs the fbdev driver with GLX off), which is what lets them leave out Mesa and LLVM.
5. Unpack only each list into its own root and run step 3 with `MISSING=1` on it: nothing missing.

Measured on devices, 2026-12-15: fbdev boards 241 MB download, 483 MB on disk; DRM boards 317 MB
download, 688 MB on disk; the full install 371 MB and about 700 MB.

Names only go in the lists: Alpine keeps one version of each package per branch. A later version
that needs a library a list lacks is caught at install (`MissingLibraries`), and the install falls
back to the full one.
