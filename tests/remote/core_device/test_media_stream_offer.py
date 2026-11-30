import plistlib
import re
import zlib
from typing import Any

import pytest

from pymobiledevice3.remote.core_device import media_stream_offer
from pymobiledevice3.remote.core_device.media_stream_offer import (
    build_media_blob_video,
    build_negotiator_offer_video,
)


def _codec_bank_features(blob: bytes) -> list[str]:
    """Return the ``FLS;...`` feature strings in codec-bank order."""
    return [m.group(0).decode() for m in re.finditer(rb"FLS;[A-Za-z0-9:;,/-]*", blob)]


def test_default_offer_does_not_forbid_resolution_adaptation() -> None:
    # ``VRAE:0`` makes the device encoder drop frames under motion (the browser
    # "smear"); the default offer must not declare it in either bank.
    blob = build_media_blob_video(0x12345678)
    assert _codec_bank_features(blob) == ["FLS;SW:1;", "FLS;SW:1;"]
    assert b"VRAE" not in blob


def test_feature_override_reaches_the_pt100_bank() -> None:
    blob = build_media_blob_video(0x12345678, avc_features="FLS;VRAE:0;SW:1;")
    assert _codec_bank_features(blob) == ["FLS;SW:1;", "FLS;VRAE:0;SW:1;"]


def test_video_blob_still_matches_xcode_capture() -> None:
    # The byte-equivalence regression check pins the builder to the captured
    # Xcode offer when asked for the capture's own knobs.
    media_stream_offer._self_check()


def test_negotiator_offer_embeds_default_blob() -> None:
    offer = plistlib.loads(build_negotiator_offer_video("CALL-ID", 0x12345678))
    blob = zlib.decompress(offer["avcMediaStreamNegotiatorMediaBlob"])
    assert blob == build_media_blob_video(0x12345678)
    assert offer["avcMediaStreamNegotiatorMode"] == media_stream_offer.NEGOTIATOR_MODE_VIDEO


def protobuf_varint(data: bytes, offset: int) -> tuple[int, int]:
    value, shift = 0, 0
    while True:
        byte = data[offset]
        offset += 1
        value |= (byte & 127) << shift
        if byte < 128:
            return value, offset
        shift += 7


def protobuf_fields(data: bytes) -> list[tuple[int, Any]]:
    fields = []
    offset = 0
    while offset < len(data):
        tag, offset = protobuf_varint(data, offset)
        wire = tag & 7
        value, offset = protobuf_varint(data, offset)
        if wire == 2:
            value, offset = data[offset : offset + value], offset + value
        elif wire != 0:
            raise AssertionError(f"unexpected protobuf wire type {wire}")
        fields.append((tag >> 3, value))
    return fields


@pytest.mark.parametrize("cap", [500_000, 1_000_000, 2_000_000])
def test_video_cap_changes_only_primary_bitrate_tiers(cap):
    original = protobuf_fields(build_media_blob_video(42))
    capped = protobuf_fields(build_media_blob_video(42, bitrate_cap=cap))
    assert len(original) == len(capped)
    saw_primary = False
    for (number, before), (after_number, after) in zip(original, capped):
        assert number == after_number
        if number != 9:
            assert before == after
            continue
        old_tier, new_tier = dict(protobuf_fields(before)), dict(protobuf_fields(after))
        if old_tier[1] == 0:
            saw_primary = True
            assert new_tier[2] <= cap
            assert new_tier[2] <= old_tier[2]
            assert {key: value for key, value in old_tier.items() if key != 2} == {
                key: value for key, value in new_tier.items() if key != 2
            }
        else:
            assert old_tier == new_tier
    assert saw_primary


def test_cap_is_per_offer_and_does_not_change_audio_or_defaults():
    original = build_media_blob_video(42)
    audio = media_stream_offer.build_media_blob_audio(42)
    assert build_media_blob_video(42, bitrate_cap=1_000_000) != original
    assert build_media_blob_video(42, bitrate_cap=0) == original
    assert build_media_blob_video(42) == original
    assert media_stream_offer.build_media_blob_audio(42) == audio
    with pytest.raises(ValueError):
        build_media_blob_video(42, bitrate_cap=-1)


def test_negotiator_offer_forwards_video_cap():
    offer = plistlib.loads(build_negotiator_offer_video("CALL-ID", 42, bitrate_cap=1_000_000))
    blob = zlib.decompress(offer["avcMediaStreamNegotiatorMediaBlob"])
    assert blob == build_media_blob_video(42, bitrate_cap=1_000_000)
    assert blob != build_media_blob_video(42)
