"""CAD 解析器测试：DXF 渲染 PNG、ODA 优先经 xvfb、缺转换器时明确报错。"""
import base64
import io
import os

import ezdxf
import pytest

from docreader.parser.cad_parser import CADParser


def _make_dxf() -> bytes:
    doc = ezdxf.new("R2010")
    msp = doc.modelspace()
    msp.add_line((0, 0), (1000, 0))
    msp.add_line((0, 0), (0, 600))
    msp.add_lwpolyline([(0, 0), (1000, 0), (1000, 600), (0, 600)], close=True)
    msp.add_text("800x600", dxfattribs={"height": 60}).set_placement((100, 250))
    buf = io.StringIO()
    doc.write(buf)
    return buf.getvalue().encode("utf-8")


def test_dxf_renders_png_image():
    doc = CADParser(file_name="柜体.dxf", file_type="dxf").parse(_make_dxf())
    assert "![柜体.dxf](images/柜体.dxf.png)" in doc.content
    assert len(doc.images) == 1
    png = base64.b64decode(next(iter(doc.images.values())))
    assert png[:8] == b"\x89PNG\r\n\x1a\n"
    assert len(png) > 1000


def test_dwg_without_dwg2dxf_raises_clear_error(monkeypatch):
    monkeypatch.setattr(
        "docreader.parser.cad_parser.shutil.which", lambda name: None
    )
    parser = CADParser(file_name="柜体.dwg", file_type="dwg")
    with pytest.raises(ValueError, match="另存为 DXF"):
        parser.parse(b"not a real dwg")


def test_dwg_uses_oda_through_xvfb(monkeypatch, tmp_path):
    # 伪造 xvfb-run（丢 -a 后 exec）和 ODA（argv: <in> <out> ...，产出 input.dxf）
    marker = tmp_path / "xvfb_called"
    fake_xvfb = tmp_path / "xvfb-run"
    fake_xvfb.write_text(
        "#!/bin/sh\n"
        f"touch {marker}\n"
        "shift\n"
        "exec \"$@\"\n"
    )
    fake_oda = tmp_path / "ODAFileConverter"
    fake_oda.write_text(
        "#!/bin/sh\n"
        'outdir="$2"\n'
        "mkdir -p \"$outdir\"\n"
        "printf '  0\\nSECTION\\n2\\nENTITIES\\n0\\nENDSEC\\n0\\nEOF\\n' > \"$outdir/input.dxf\"\n"
    )
    fake_xvfb.chmod(0o755)
    fake_oda.chmod(0o755)
    monkeypatch.setenv("PATH", str(tmp_path) + os.pathsep + os.environ["PATH"])

    dxf = CADParser._dwg_to_dxf(b"fake dwg bytes")
    assert dxf is not None and b"ENTITIES" in dxf
    assert marker.exists()
