# -*- coding: utf-8 -*-
"""CAD 图纸解析：DXF/DWG 渲染成 PNG，交给 Go 侧 VLM 识别。

DXF 用 ezdxf + matplotlib 渲染；DWG 优先经 ODA File Converter 转 DXF
（保真度最高），ODA 缺失或失败时回退 libredwg 的 dwg2dxf。
两者都不可用时给出明确提示（建议另存 DXF），不让上游静默失败。
"""
import base64
import io
import logging
import os
import shutil
import subprocess
import tempfile
import threading

from docreader.models.document import Document
from docreader.parser.base_parser import BaseParser

logger = logging.getLogger(__name__)

# ODA 每次转换都会起一个 Xvfb + ODA 进程（各 ~100-200MB），并发上传图纸时
# 用信号量限流，避免 DS925+ 上瞬时进程数失控。
# ponytail: 固定上限 2，若业务批量吞吐成为瓶颈再按 CPU/内存实测调大或改队列。
_ODA_SEMAPHORE = threading.BoundedSemaphore(2)


class CADParser(BaseParser):
    """Render DXF/DWG drawings to a PNG so the Go-side VLM can read them.

    三通道（2026-08-18 用户明确）：
    1. 转 DXF 提取文字层（TEXT/MTEXT 实体，含块内）拼进附件正文——ds Flash 无视觉
       也能直接读到图纸文字（柜型名/尺寸标注/材料/数量）。
    2. 渲染高分辨率 PNG——VLM 视觉读图（图太小会读不出尺寸，实测 639×538 空、
       875×735 可读）。
    3. 文字层随 ocr_text 进 quote-vision 的 cross_check(pages, ocr_text)——与 VLM
       视觉尺寸交叉验证：同值→佐证消除 uncertain、文字层值→text_confirmed。
    """

    def parse_into_text(self, content: bytes) -> Document:
        ext = (self.file_type or os.path.splitext(self.file_name)[1].lstrip(".")).lower()
        if ext == "dwg":
            dxf = CADParser._dwg_to_dxf(content)
            if dxf is None:
                raise ValueError(
                    "DWG 解析需要 ODA File Converter 或 libredwg-tools（dwg2dxf），"
                    "当前环境均不可用；请先另存为 DXF 再上传"
                )
        else:
            dxf = content
        png = CADParser._dxf_to_png(dxf)
        ref = f"images/{os.path.basename(self.file_name)}.png"
        text_layer = CADParser._extract_text_layer(dxf)
        text = (
            f"<CAD文字层>\n{text_layer}\n</CAD文字层>\n\n"
            f"![{self.file_name}]({ref})\n\n"
            "CAD 图纸已渲染为图片，请用视觉模型识别尺寸标注、材料、结构与数量。"
        )
        return Document(content=text, images={ref: base64.b64encode(png).decode()})

    @staticmethod
    def _extract_text_layer(dxf: bytes, max_items: int = 120) -> str:
        """从 DXF 提取全部 TEXT/MTEXT 文字实体（含块定义内，真实图纸文字常
        躺在命名块里）。返回按出现顺序去重的文字清单；无文字返回空串。

        这是「转 dxf 出文字」通道：ds Flash 无需视觉即可读到图纸事实，
        同时作为 ocr_text 供 quote-vision 与 VLM 视觉尺寸交叉验证。
        """
        import ezdxf

        if dxf[:6].startswith(b"AC10"):
            stream = io.BytesIO(dxf)
        else:
            stream = io.StringIO(
                dxf.decode("utf-8", errors="replace").replace("\r\n", "\n")
            )
        try:
            doc = ezdxf.read(stream)
        except Exception:
            return ""
        seen = set()
        lines = []
        for block in doc.blocks:
            for e in list(block):
                t = e.dxftype()
                if t not in ("TEXT", "MTEXT"):
                    continue
                try:
                    v = e.dxf.text if t == "TEXT" else e.text
                except Exception:
                    continue
                v = (v or "").replace("\r", " ").replace("\n", " ").strip()
                if not v:
                    continue
                key = v.casefold()
                if key in seen:
                    continue
                seen.add(key)
                lines.append(v[:200])
                if len(lines) >= max_items:
                    break
            if len(lines) >= max_items:
                break
        return "\n".join(lines)

    @staticmethod
    def _dxf_to_png(content: bytes) -> bytes:
        import ezdxf
        import matplotlib

        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
        from ezdxf.addons.drawing import Frontend, RenderContext
        from ezdxf.addons.drawing.matplotlib import MatplotlibBackend
        from ezdxf.addons.drawing.config import (
            BackgroundPolicy,
            ColorPolicy,
            Configuration,
        )
        # 复杂图纸每跳过/处理一个实体都会打一条 INFO 日志（还会进 docker logs），
        # 万级实体时日志开销本身就让遍历到分钟级；渲染过程只留 WARNING 以上。
        logging.getLogger("ezdxf").setLevel(logging.WARNING)

        if content[:6].startswith(b"AC10"):
            stream = io.BytesIO(content)  # 二进制 DXF
        else:
            # ODA/libredwg 输出的 DXF 是 CRLF 文本流；StringIO 保留 \r 会让
            # 310 二进制值末尾多出 \r 变成奇长，ezdxf 报 Invalid binary data。
            # readfile 走通用换行会转 LF，这里手动归一化保持一致。
            stream = io.StringIO(
                content.decode("utf-8", errors="replace").replace("\r\n", "\n")
            )
        doc = ezdxf.read(stream)
        msp = doc.modelspace()
        # 复杂图纸（3DSOLID/HATCH/MESH/SURFACE）会让 ezdxf 渲染走到分钟级
        # （HATCH 填充单实体 30s 超时、3DSOLID 逐个 skipped），而报价/结构识别
        # 只需要轮廓线、尺寸与文字。渲染前删除重型实体；不可见实体交给绘制层
        # 跳过（日志已降 WARNING，逐实体预删在大图上是额外瓶颈）。
        # ponytail: 若某类图纸必须看填充/实体造型，再按图层白名单精确裁剪。
        # HATCH/3DSOLID 常在块定义里（INSERT 引用的块），只删 modelspace 不够，
        # 块内 HATCH 渲染仍会逐个 30s 超时。遍历全部块定义删除重型实体。
        for block in doc.blocks:
            for e in list(block):
                if e.dxftype() in ("3DSOLID", "HATCH", "MESH", "SURFACE", "REGION"):
                    try:
                        block.delete_entity(e)
                    except Exception:
                        pass
        # 高分辨率渲染（2026-08-18）：原 figsize=(14,10) dpi=110 输出仅 639×538，
        # VLM 读不出图上标注（实测 dims=[] 空）；提到 dpi=200 后约 1160×980，
        # 同图 VLM 可读 3124/8310/1797/5631 mm 等尺寸。无损渲染=不压缩、黑线白底。
        fig = plt.figure(figsize=(14, 10), dpi=200)
        ax = fig.add_axes([0, 0, 1, 1])
        ax.set_aspect("equal")
        ax.axis("off")
        ctx = RenderContext(doc)
        # CAD 常声明 SimSun/SIMPLEX 等容器没有的字体，ezdxf 走自己的字体解析，
        # 找不到就退回无中文字形的默认字体（中文成方块）。把全部文字样式
        # 指到已注册的 CJK 字体 wqy-zenhei（容器装 fonts-wqy-zenhei）。
        from ezdxf.fonts.font_face import FontFace

        for _name in list(ctx.fonts):
            ctx.fonts[_name] = FontFace(
                family="WenQuanYi Zen Hei",
                filename="wqy-zenhei.ttc",
                style="Regular",
                weight=400,
            )
        # 强制黑线白底：默认 ACI 7 会画成白线，白底上不可见导致渲染空白
        cfg = Configuration(
            color_policy=ColorPolicy.BLACK, background_policy=BackgroundPolicy.WHITE
        )
        Frontend(ctx, MatplotlibBackend(ax), config=cfg).draw_layout(msp, finalize=True)
        ax.autoscale()
        buf = io.BytesIO()
        fig.savefig(buf, format="png", facecolor="white", bbox_inches="tight", pad_inches=0.05)
        plt.close(fig)
        png = buf.getvalue()
        if len(png) < 1000:
            raise ValueError("DXF 渲染结果为空")
        return png

    @staticmethod
    def _dwg_to_png(content: bytes) -> bytes:
        dxf = CADParser._dwg_to_dxf(content)
        if dxf is None:
            raise ValueError(
                "DWG 解析需要 ODA File Converter 或 libredwg-tools（dwg2dxf），"
                "当前环境均不可用；请先另存为 DXF 再上传"
            )
        try:
            return CADParser._dxf_to_png(dxf)
        except Exception as exc:
            raise ValueError(
                "DWG 转换后的 DXF 无法解析（可能图纸结构损坏或转换器不支持的对象），"
                f"请在设计软件中另存为 DXF 再上传。详情：{str(exc)[:160]}"
            ) from exc

    @staticmethod
    def _dwg_to_dxf(content: bytes) -> bytes | None:
        """优先 ODA File Converter，失败/缺失回退 libredwg。返回 DXF 字节或 None。"""
        with tempfile.TemporaryDirectory() as td:
            src = os.path.join(td, "input.dwg")
            with open(src, "wb") as f:
                f.write(content)
            oda = shutil.which("ODAFileConverter")
            if oda:
                with _ODA_SEMAPHORE:
                    outdir = os.path.join(td, "oda_out")
                    os.makedirs(outdir, exist_ok=True)
                    # ODA 是 Qt 程序，无显示环境必须经 xvfb-run 才能启动
                    xvfb = shutil.which("xvfb-run")
                    cmd = (
                        [xvfb, "-a", oda, td, outdir, "ACAD2018", "DXF", "0", "1"]
                        if xvfb else
                        [oda, td, outdir, "ACAD2018", "DXF", "0", "1"]
                    )
                    proc = subprocess.run(
                        cmd,
                        capture_output=True, timeout=300,
                    )
                out = os.path.join(outdir, "input.dxf")
                if proc.returncode == 0 and os.path.exists(out):
                    with open(out, "rb") as f:
                        # ODA 输出不要剥 310 块：实测剥离会破坏 BLOCK_RECORD
                        # 结构（LEADER 错位）；二进制报错由 LF 归一化解决。
                        return f.read()
                logger.warning("ODA 转换失败(%s)，回退 libredwg：%s",
                               proc.returncode, proc.stdout.decode(errors="replace")[-200:])
            dwg2dxf = shutil.which("dwg2dxf")
            if not dwg2dxf:
                return None
            out = os.path.join(td, "output.dxf")
            proc = subprocess.run(
                [dwg2dxf, "-o", out, src], capture_output=True, timeout=180
            )
            if proc.returncode != 0 or not os.path.exists(out):
                logger.warning("dwg2dxf 转换失败(%s)：%s",
                               proc.returncode, proc.stderr.decode(errors="replace")[:300])
                return None
            with open(out, "rb") as f:
                dxf = f.read()
            # libredwg 输出的 DXF 常含 310/311 二进制块（缩略图/代理数据），ezdxf 的
            # ASCII 解析会报 "Invalid binary data"；识别不需要这些块，整对剥掉。
            return CADParser._strip_binary_chunks(dxf)

    @staticmethod
    def _strip_binary_chunks(dxf: bytes) -> bytes:
        text = dxf.decode("utf-8", errors="replace")
        lines = text.splitlines()
        out = []
        i = 0
        while i < len(lines):
            code = lines[i].strip()
            if code in ("310", "311", "312", "313") and i + 1 < len(lines):
                i += 2
                continue
            out.append(lines[i])
            i += 1
        return "\n".join(out).encode("utf-8", errors="replace")
