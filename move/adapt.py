# Fits a checkpoint to the kernel it will be restored on. argv: image dir, "apparmor" or "none" (what the target has), then the
# /proc and /sys paths the target lacks. Changes nothing the target can keep, and prints every change.
import glob, sys, pycriu
d, lsm, missing = sys.argv[1], sys.argv[2], set(sys.argv[3:])
def edit(pattern, change):
    for f in sorted(glob.glob(f"{d}/{pattern}")):
        with open(f, "rb") as h: img = pycriu.images.load(h)
        if change(img):
            with open(f, "wb") as h: pycriu.images.dump(img, h)
def masks(img): # a mask over a path that does not exist hides nothing
    gone = [e["mountpoint"] for e in img["entries"] if e["mountpoint"] in missing]
    img["entries"] = [e for e in img["entries"] if e["mountpoint"] not in missing]
    for g in gone: print("dropped the mask over", g)
    return gone
def inventory(img): return img["entries"][0].pop("lsmtype", None) is not None
def label(img):
    creds = img["entries"][0].get("thread_core", {}).get("creds", {}); was = creds.pop("lsm_profile", None); creds.pop("lsm_sockcreate", None)
    if was: print("dropped the AppArmor profile", was)
    return was
edit("mountpoints-*.img", masks)
if lsm == "none": edit("inventory.img", inventory); edit("core-*.img", label)
