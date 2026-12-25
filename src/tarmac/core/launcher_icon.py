"""Rasterize the Tarmac runway and jet mark for macOS without image dependencies."""

import math
import shutil
import struct
import subprocess
import tempfile
import zlib
from pathlib import Path

# Native ICNS PNG slots, including the 16 px icon used in Spotlight lists.
_ICON_TYPES = {
    16: b"icp4", 32: b"icp5", 64: b"icp6", 128: b"ic07",
    256: b"ic08", 512: b"ic09", 1024: b"ic10",
}
_BG = (16, 21, 28)
_RUNWAY = ((25, 13), (39, 13), (49, 54), (15, 54))
_EDGES = (((25, 13), (27, 13), (18, 54), (15, 54)), ((37, 13), (39, 13), (49, 54), (46, 54)))
_MARKINGS = (
    *((((31, y), (33, y), (33, y + 5), (31, y + 5))) for y in (17, 26, 35)),
    ((23, 47), (25, 47), (25, 52), (22, 52)),
    ((27, 47), (29, 47), (29, 52), (26, 52)),
    ((35, 47), (37, 47), (38, 52), (35, 52)),
    ((39, 47), (41, 47), (42, 52), (39, 52)),
)
_JET = (
    (32, 11), (34, 15), (34.5, 25), (46, 32), (46, 35), (34.5, 31), (34, 40), (39, 43), (39, 46),
    (32, 44), (25, 46), (25, 43), (30, 40), (29.5, 31), (18, 35), (18, 32), (29.5, 25), (30, 15),
)


def _rounded_distance(x: float, y: float, half_width: float, half_height: float, radius: float) -> float:
    dx = abs(x) - half_width + radius
    dy = abs(y) - half_height + radius
    return math.hypot(max(dx, 0), max(dy, 0)) + min(max(dx, dy), 0) - radius


def _chunk(kind: bytes, data: bytes) -> bytes:
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))


def _png(size: int) -> bytes:
    # Coordinate system and layers match assets/icon.svg.
    scale = 64 / size
    angle = math.radians(37)
    cosine, sine = math.cos(angle), math.sin(angle)
    jet = tuple(
        (32 + (x - 32) * cosine - (y - 29) * sine, 29 + (x - 32) * sine + (y - 29) * cosine)
        for x, y in _JET
    )
    layers = [
        (_RUNWAY, (38, 55, 71)), *((edge, (113, 136, 156)) for edge in _EDGES),
        *((mark, (239, 243, 247)) for mark in _MARKINGS), (jet, (255, 196, 106)),
    ]
    pixels = bytearray()
    for row in range(size):
        pixels.append(0)  # PNG scanline filter: None
        offset = len(pixels)
        y = (row + 0.5) * scale
        for column in range(size):
            x = (column + 0.5) * scale - 32
            distance = _rounded_distance(x, y - 32, 32, 32, 14)
            alpha = round(255 * min(1, max(0, 0.5 - distance / scale)))
            pixels.extend((*_BG, alpha))
        for polygon, rgb in layers:
            crossings = sorted(
                (ax + (y - ay) * (bx - ax) / (by - ay)) / scale
                for (ax, ay), (bx, by) in zip(polygon, (*polygon[1:], polygon[0]), strict=True)
                if min(ay, by) <= y < max(ay, by)
            )
            for left, right in zip(crossings[::2], crossings[1::2], strict=True):
                first, last = math.floor(left), math.ceil(right)
                for column in range(first, last):
                    coverage = min(right, column + 1) - max(left, column)
                    index = offset + column * 4
                    for channel, value in enumerate(rgb):
                        original = pixels[index + channel]
                        pixels[index + channel] = round(original + (value - original) * coverage)
    return (
        b"\x89PNG\r\n\x1a\n"
        + _chunk(b"IHDR", struct.pack(">IIBBBBB", size, size, 8, 6, 0, 0, 0))
        + _chunk(b"IDAT", zlib.compress(pixels))
        + _chunk(b"IEND", b"")
    )


def write_icns(path: Path) -> None:
    pngs = {size: _png(size) for size in _ICON_TYPES}
    if shutil.which("iconutil"):
        with tempfile.TemporaryDirectory(dir=path.parent) as directory:
            iconset = Path(directory) / "Tarmac.iconset"
            iconset.mkdir()
            for size in (16, 32, 128, 256, 512):
                (iconset / f"icon_{size}x{size}.png").write_bytes(pngs[size])
                (iconset / f"icon_{size}x{size}@2x.png").write_bytes(pngs[size * 2])
            try:
                subprocess.run(
                    ["iconutil", "-c", "icns", iconset, "-o", path], capture_output=True, check=True, timeout=15,
                )
                return
            except (OSError, subprocess.SubprocessError):
                # The same PNGs can be embedded directly if iconutil is unavailable.
                pass
    chunks = b"".join(
        kind + struct.pack(">I", len(pngs[size]) + 8) + pngs[size] for size, kind in _ICON_TYPES.items()
    )
    path.write_bytes(b"icns" + struct.pack(">I", len(chunks) + 8) + chunks)
