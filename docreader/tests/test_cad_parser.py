# -*- coding: utf-8 -*-
"""CAD 解析器最小自检：注册路由 + DXF 渲染/文字层（重依赖缺失时跳过）。

CAD 通道是工程图纸进入报价链路的入口，路由错误会让 .dxf/.dwg 落到通用解析器
并静默产出空正文。这里覆盖两件事：
  1. builtin 引擎确实把 dxf/dwg 交给 CADParser（纯导入，无重依赖）；
  2. 一个最小 ASCII DXF 能渲染出 PNG 并抽出文字层（需要 ezdxf/matplotlib，
     缺失时 skip，不让环境问题伪装成解析失败）。
"""
import base64
import importlib.util
import unittest

from docreader.parser.cad_parser import CADParser
from docreader.parser.registry import BUILTIN_ENGINE, registry

# 最小合法 ASCII DXF：一个 TEXT 实体，内容 VDONE-TEST-DIM-1200。
MINIMAL_DXF = b"""0
SECTION
2
HEADER
0
ENDSEC
0
SECTION
2
ENTITIES
0
TEXT
8
0
10
0.0
20
0.0
30
0.0
40
2.5
1
VDONE-TEST-DIM-1200
0
ENDSEC
0
EOF
"""

HAS_EZDXF = importlib.util.find_spec("ezdxf") is not None
HAS_MATPLOTLIB = importlib.util.find_spec("matplotlib") is not None


class CADParserRoutingTest(unittest.TestCase):
    def test_builtin_registry_routes_dxf_to_cad_parser(self):
        self.assertIs(registry.get_parser_class(BUILTIN_ENGINE, "dxf"), CADParser)

    def test_builtin_registry_routes_dwg_to_cad_parser(self):
        self.assertIs(registry.get_parser_class(BUILTIN_ENGINE, "dwg"), CADParser)


@unittest.skipUnless(HAS_EZDXF and HAS_MATPLOTLIB, "ezdxf/matplotlib not installed")
class CADParserRenderTest(unittest.TestCase):
    def test_dxf_renders_png_and_keeps_text_layer(self):
        parser = CADParser(file_name="vdone-test.dxf", file_type="dxf")

        document = parser.parse_into_text(MINIMAL_DXF)

        self.assertIn("VDONE-TEST-DIM-1200", document.content)
        self.assertIn("<CAD文字层>", document.content)
        self.assertEqual(len(document.images), 1)
        ref, payload = next(iter(document.images.items()))
        self.assertTrue(ref.endswith("vdone-test.dxf.png"))
        raw = base64.b64decode(payload)
        # PNG magic: a rendered drawing must not degrade to an empty/HTML payload.
        self.assertEqual(raw[:8], b"\x89PNG\r\n\x1a\n")


if __name__ == "__main__":
    unittest.main()
