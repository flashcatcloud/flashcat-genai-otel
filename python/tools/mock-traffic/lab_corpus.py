"""Text corpus for the lab mode of mock_traffic.py.

Everything here ends up in reported content (user questions, answers, tool results, documents), so it must read like a
real application: no design names, no English label values, and nothing that matches the SDK's masking patterns
(email addresses, ID card numbers, 16+ digit runs, 11-digit mobile numbers). Order numbers are `A` plus five digits.

Generated documents are built from chapter and article fragments with a per-document seed, so the same document always
has the same text and no two articles in one document are identical.
"""

from __future__ import annotations

import datetime as dt
import functools
import json
import random
import zlib

# ---------------------------------------------------------------------------
# Shared fill values.
# ---------------------------------------------------------------------------

ITEMS = ["蓝牙耳机", "运动鞋", "保温杯", "机械键盘", "羽绒服", "电饭煲", "台灯", "双肩包", "显示器", "洗面奶", "电动牙刷", "瑜伽垫"]
CITIES = ["杭州", "上海", "成都", "南京", "武汉", "西安", "深圳", "苏州"]
DISTRICTS = ["西湖区", "浦东新区", "高新区", "鼓楼区", "江汉区", "雁塔区", "南山区", "工业园区"]
STREETS = ["文三路", "张江路", "天府大道", "中山北路", "解放大道", "科技路", "深南大道", "星湖街"]
SURNAMES = "张王李赵刘陈杨黄周吴"


def order_id(rng: random.Random) -> str:
    return f"A{rng.randint(10000, 99999)}"


def fill(template: str, rng: random.Random, oid: str | None = None) -> tuple[str, dict]:
    """Fill a question or answer template. Returns the text and the values used, so callers can reuse the order number."""
    values = {
        "oid": oid or order_id(rng), "item": rng.choice(ITEMS), "city": rng.choice(CITIES),
        "district": rng.choice(DISTRICTS), "threshold": rng.choice([99, 199, 299, 499]),
        "discount": rng.choice([10, 15, 20, 30]), "coupon": f"VIP{rng.randint(1000, 9999)}",
    }
    return template.format(**values), values


def address(rng: random.Random) -> str:
    return f"{rng.choice(CITIES)}{rng.choice(DISTRICTS)}{rng.choice(STREETS)}{rng.randint(1, 300)}号"


# ---------------------------------------------------------------------------
# Customer service intents. `with_order` questions carry an order number and lead to lookup_order;
# `without_order` questions lead to search_faq.
# ---------------------------------------------------------------------------

INTENTS: dict[str, dict] = {
    "track_shipment": {
        "with_order": [
            "我的订单 {oid} 到哪了？", "快递怎么还没到，订单号 {oid}", "帮我查一下 {oid} 的物流",
            "{oid} 显示已发货三天了，现在在哪", "包裹什么时候能送到？单号 {oid}", "物流信息一直没更新，订单 {oid}",
            "查下订单 {oid} 的配送进度", "我买的{item}发货了吗，订单 {oid}", "订单 {oid} 是哪家快递",
            "能看下 {oid} 现在到哪个城市了吗", "{oid} 预计几号送达", "麻烦查询物流，订单号是 {oid}",
        ],
        "without_order": [
            "快递怎么还没到", "{item}还在路上吗？下单好几天了", "物流一直显示运输中是什么情况",
            "发货后一般几天能到{city}", "快递员今天会来吗", "包裹显示已签收但我没收到怎么办", "在哪里看物流详情",
        ],
        "answers_order": [
            "订单 {oid} 已到达{city}转运中心，预计明天送达。", "订单 {oid} 正在派送中，快递员今天下午会联系您。",
            "订单 {oid} 由顺丰承运，目前在{city}，预计后天送达。",
        ],
        "answers_faq": [
            "一般发货后两到三天送达，偏远地区会多一到两天，可以在订单详情的物流页查看最新轨迹。",
            "物流超过三天没有更新的，可以在订单详情里点“物流异常”，我们会在一天内联系承运方核实。",
        ],
        "faq_top": "物流与配送时效",
    },
    "refund_return": {
        "with_order": [
            "订单 {oid} 我要退款", "退款什么时候到账？订单 {oid}", "我取消了订单 {oid}，钱怎么还没退",
            "不想要了，{oid} 能退吗", "退款被拒绝了，订单 {oid}", "退款退到哪里了，订单 {oid}",
            "申请仅退款，订单 {oid} 没收到货", "退货运费谁出？订单 {oid}", "部分退款怎么申请，订单 {oid}", "帮我把 {oid} 退了",
        ],
        "without_order": [
            "七天无理由退货怎么操作", "{item}有质量问题，申请退货退款", "{item}收到是坏的，要求退款",
            "怎么撤销退款申请", "拆封了还能退货吗", "退货要自己寄回吗",
        ],
        "answers_order": [
            "已为订单 {oid} 提交退款申请，审核通过后三到五个工作日原路退回。",
            "订单 {oid} 的退款已原路退回，银行卡到账可能需要一到三个工作日。",
        ],
        "answers_faq": [
            "七天无理由退货请在订单详情页点“申请售后”，寄回后我们会尽快退款。",
            "质量问题的退货运费由我们承担，请上传照片后提交退款申请。",
        ],
        "faq_top": "退货退款政策",
    },
    "invoice": {
        "with_order": [
            "订单 {oid} 怎么开发票", "我要开增值税专用发票，订单 {oid}", "发票抬头写错了，能重开吗？订单 {oid}",
            "能开纸质发票吗？订单 {oid}", "我的发票什么时候能开出来，订单 {oid}", "订单 {oid} 的发票金额不对",
            "请帮我给订单 {oid} 开一张发票",
        ],
        "without_order": [
            "电子发票在哪里下载", "公司报销需要发票，{item}那单怎么开", "发票税号填错了怎么改", "开票信息要填哪些",
            "能把两个订单合并开一张发票吗", "个人抬头的发票怎么开", "专票需要提供什么资料",
        ],
        "answers_order": [
            "订单 {oid} 确认收货后可在订单详情页申请电子发票，一天内开具完成。",
            "订单 {oid} 的发票抬头可以在订单详情页修改，修改后会重新开具。",
        ],
        "answers_faq": [
            "电子发票可以在“我的订单-发票”里下载 PDF。", "增值税专用发票需要提供公司名称、税号、开户行和账号。",
        ],
        "faq_top": "发票开具说明",
    },
    "change_address": {
        "with_order": [
            "订单 {oid} 的收货地址写错了，能改吗", "我搬家了，{oid} 帮我改到{city}", "收货人电话填错了，订单 {oid}",
            "能把 {oid} 改成送到公司吗", "订单 {oid} 想换个收件人", "地址少写了门牌号，{oid}",
            "已经发货了还能改地址吗？订单 {oid}", "把订单 {oid} 的地址改成{city}{district}",
        ],
        "without_order": [
            "还没发货的订单怎么改地址", "下单时选错地址了", "收货地址能改到另一个城市吗", "怎么修改默认收货地址",
            "收件人名字写错了怎么办", "能不能改成自提",
        ],
        "answers_order": [
            "订单 {oid} 还未发货，收货地址已为您修改为{city}{district}。",
            "订单 {oid} 已发货，可以联系快递改派，我已帮您提交改址申请。",
        ],
        "answers_faq": [
            "未发货订单可以在订单详情页点“修改地址”自行修改。", "已发货的订单只能申请快递改派，跨城市改址需要人工确认。",
        ],
        "faq_top": "修改收货信息",
    },
    "coupon": {
        "with_order": [
            "订单 {oid} 取消了，用掉的券能退回吗", "订单 {oid} 结账时优惠券没生效", "订单 {oid} 用了满减券，退一件商品券怎么算",
            "{oid} 这单为什么没用上会员券", "订单 {oid} 的优惠金额不对",
        ],
        "without_order": [
            "满 {threshold} 减 {discount} 的券为什么结账时选不了", "新人券能和店铺券叠加吗", "优惠券今天到期，几点之前下单还有效",
            "用积分兑换的优惠券在哪儿领", "会员生日送的券可以和店铺券一起用吗", "券码 {coupon} 要在哪个页面兑换", "领到的券为什么显示不可用",
        ],
        "answers_order": [
            "订单 {oid} 取消后，仍在有效期内的券已退回您的券包。", "订单 {oid} 的商品不在券的适用范围内，所以没有抵扣。",
        ],
        "answers_faq": [
            "请查看购物车中符合券面范围的商品金额是否达到门槛。", "新人券和店铺券不能同时使用，同一笔订单只能选择其中一张。",
        ],
        "faq_top": "优惠券使用规则",
    },
    "account_security": {
        "with_order": [
            "下单 {oid} 时提示账号异常，现在登录不上了", "订单 {oid} 是用旧手机号下的，换绑后还能查到吗",
            "账号被锁了，订单 {oid} 还没付款怎么办", "注销账号前订单 {oid} 还没收货，会受影响吗", "订单 {oid} 付款时一直要求重新验证身份",
        ],
        "without_order": [
            "登录不上了，一直提示密码错误", "怎么换绑手机号", "收不到登录验证码怎么办", "账号怎么注销", "怎么修改登录密码",
            "账号在别的设备登录了，怎么踢下线", "怎么开启登录保护",
        ],
        "answers_order": [
            "订单 {oid} 不受账号状态影响，解锁账号后可以继续付款。", "换绑手机后订单 {oid} 仍在原账号下，可以正常查看。",
        ],
        "answers_faq": [
            "密码连续输错会临时锁定，请在登录页点“忘记密码”重置。", "在“账号与安全”里可以换绑手机、修改密码和开启登录保护。",
        ],
        "faq_top": "账号与安全",
    },
}

# Tone wrappers. The tone sits in the user's own sentence so it can be judged run by run.
TONES: dict[str, list[str]] = {
    "neutral": ["{question}", "您好，想咨询一下。{question}", "我想确认这件事。{question}"],
    "satisfied": ["谢谢，刚才的说明很有帮助！还有个小问题：{question}", "太好了，之前的问题解决了。顺便确认一下，{question}", "这次帮大忙了，多谢！再问一下：{question}"],
    "confused": ["我有点糊涂，不确定自己理解对了。{question}", "抱歉，我没看懂刚才的说明，能解释清楚吗？{question}", "我看不明白，能换个说法吗？{question}"],
    "frustrated": ["我已经问两遍了，还是没解决。{question}", "刚才那堆回答一点都没帮到我，再问一次：{question}", "我照你说的试了半天也不行，能给个能用的答复吗？{question}"],
    "angry": ["太离谱了！再这么糊弄我就卸载不用了！{question}", "这服务真让人生气，最后问一遍：{question}", "简直受够了，解决不了我再也不用你们了！{question}"],
}

ORDER_LOOKUP_FAILED = [
    "抱歉，暂时没查到这笔订单，请稍后再试，或者转人工客服帮您核实。",
    "抱歉，系统暂时查不到这笔订单的信息，建议您稍后再试或联系人工客服。",
]

ORDER_STATUSES = [("shipped", "已发货"), ("delivered", "已签收"), ("packing", "打包中"), ("in_transit", "运输中")]

# ---------------------------------------------------------------------------
# Pasted content: a logistics trace, a chat transcript or an order detail page, 600 to 1500 characters.
# ---------------------------------------------------------------------------

_TRACK_EVENTS = [
    "快件已揽收", "快件已到达【{city}转运中心】", "快件已从【{city}转运中心】发出，下一站【{city2}分拨中心】",
    "快件在【{city}分拨中心】完成分拣", "快件已到达【{city}{district}营业部】", "派送中，快递员正在为您派送",
    "快件因天气原因延误，正在加紧转运", "快件已装车，准备发往【{city2}】",
]
_CHAT_USER = [
    "我的包裹到底什么时候能到", "这个订单能不能加急", "我昨天就问过了还是没消息", "物流页面一直不动",
    "能帮我催一下快递吗", "我明天不在家，能改个时间送吗", "包装好像破了，能先验货吗", "那我再等等吧",
]
_CHAT_AGENT = [
    "您好，请问有什么可以帮您？", "已经帮您登记催件，请耐心等待", "目前显示包裹在转运中，预计一到两天送达",
    "非常抱歉给您带来不便", "我已经备注了您的需求", "请问还有其他问题吗", "签收前可以当面验货",
]
_COLORS = ["黑色", "白色", "灰色", "蓝色", "米色"]
_SPECS = ["标准版", "升级版", "大号", "中号", "两件装"]


def _track_line(rng: random.Random, i: int, base: dt.datetime) -> str:
    t = base - dt.timedelta(hours=7 * i + rng.randint(0, 5), minutes=rng.randint(0, 59))
    ev = rng.choice(_TRACK_EVENTS).format(city=rng.choice(CITIES), city2=rng.choice(CITIES), district=rng.choice(DISTRICTS))
    return f"{t:%Y-%m-%d %H:%M} {ev}"


def _chat_line(rng: random.Random, i: int, base: dt.datetime) -> str:
    t = base + dt.timedelta(minutes=2 * i)
    who, pool = ("用户", _CHAT_USER) if i % 2 == 0 else ("客服", _CHAT_AGENT)
    return f"{who} {t:%m-%d %H:%M}：{rng.choice(pool)}"


def _order_lines(rng: random.Random, oid: str) -> list[str]:
    head = [f"订单编号：{oid}", f"下单时间：{dt.date.today() - dt.timedelta(days=rng.randint(2, 9)):%Y-%m-%d} {rng.randint(8, 22):02d}:{rng.randint(0, 59):02d}",
            "订单状态：已发货", "支付方式：在线支付"]
    return head


def _order_item(rng: random.Random, k: int) -> str:
    price = rng.randint(29, 1299)
    qty = rng.randint(1, 3)
    return (f"商品{k}：{rng.choice(ITEMS)}（{rng.choice(_COLORS)}，{rng.choice(_SPECS)}）  数量：{qty}  单价：¥{price}.00  "
            f"小计：¥{price * qty}.00")


def paste_text(rng: random.Random, oid: str | None = None) -> str:
    """Return pasted content of 600 to 1500 characters."""
    kind = rng.choice(("track", "chat", "order"))
    target = rng.randint(650, 1400)
    base = dt.datetime.now().replace(second=0, microsecond=0)
    lines: list[str] = []
    if kind == "order":
        lines = _order_lines(rng, oid or order_id(rng))
        tail = [f"收货人：{rng.choice(SURNAMES)}**", f"收货地址：{rng.choice(CITIES)}{rng.choice(DISTRICTS)}{rng.choice(STREETS)}**号",
                "联系电话：已隐藏", f"物流公司：顺丰速运  运单号：SF{rng.randint(10 ** 9, 10 ** 10 - 1)}"]
        k = 0
        while len("\n".join(lines + tail)) < target:
            k += 1
            lines.append(_order_item(rng, k))
        lines += tail
    else:
        make = _track_line if kind == "track" else _chat_line
        while len("\n".join(lines)) < target:
            lines.append(make(rng, len(lines), base))
    text = "\n".join(lines)
    while len(text) > 1500:
        lines.pop(-2 if kind == "order" else -1)
        text = "\n".join(lines)
    return text


# ---------------------------------------------------------------------------
# Order operations.
# ---------------------------------------------------------------------------

SHIPMENT_QUESTIONS = [
    "订单 {oid} 配送到哪了？三天没动了", "帮我看看 {oid} 现在到哪了", "{oid} 物流好几天没更新了，什么情况",
    "订单 {oid} 什么时候能送到", "我的{item}订单 {oid} 还在路上吗", "查一下订单 {oid} 的配送进度",
    "{oid} 一直显示运输中，能催一下吗", "订单 {oid} 说今天到，现在还没消息", "麻烦查下 {oid} 的快递到{city}了没有",
    "订单 {oid} 是不是卡在转运中心了",
]
REDIRECT_QUESTIONS = [
    "订单 {oid} 已经发货了，能帮我改派到{address}吗", "我临时出差，{oid} 麻烦改送到{address}",
    "订单 {oid} 的包裹想改到{address}，还来得及吗", "把已发货的订单 {oid} 转寄到{address}",
    "{oid} 发错地址了，请改派到{address}", "订单 {oid} 在路上了，能改派到公司地址{address}吗",
]
LOGISTICS_REPLIES = [
    "包裹目前在{city}转运中心，预计明天送达，到站后快递员会联系您。",
    "包裹已到达{city}派送站点，快递员会在今天下午送达。",
    "包裹正在发往{city}，受天气影响预计晚到半天，已为您登记催件。",
]
LOGISTICS_FAILED = [
    "暂时查不到这个包裹的物流信息，请稍后再试。",
    "物流信息暂时无法获取，我已经记录下来，稍后会再通知您。",
]
REDIRECT_REPLIES = [
    "改派已受理，包裹将改送到{address}，预计后天送达。",
    "改派申请已处理完成，新地址为{address}，快递员会按新地址派送。",
]

# ---------------------------------------------------------------------------
# Knowledge base: five covered areas, four uncovered areas.
# ---------------------------------------------------------------------------

_DIGITS = "零一二三四五六七八九"


def cn_number(n: int) -> str:
    """Chinese numerals up to 999, used for chapter and article numbers so headings carry no digits."""
    if n < 10:
        return _DIGITS[n]
    if n < 20:
        return "十" + (_DIGITS[n % 10] if n % 10 else "")
    if n < 100:
        return _DIGITS[n // 10] + "十" + (_DIGITS[n % 10] if n % 10 else "")
    h, r = divmod(n, 100)
    s = _DIGITS[h] + "百"
    if r == 0:
        return s
    if r < 10:
        return s + "零" + _DIGITS[r]
    return s + _DIGITS[r // 10] + "十" + (_DIGITS[r % 10] if r % 10 else "")


# Each entry in `qa` is (question, keywords, fact, answer). Facts are written into the documents so answers are correct.
KB_TOPICS: dict[str, dict] = {
    "travel_expense": {
        "doc": "员工差旅报销制度.pdf", "doc_title": "员工差旅报销制度",
        "handbook": "差旅与费用管理手册.pdf", "handbook_title": "差旅与费用管理手册",
        "chapters": ["总则", "出差申请与审批", "交通工具标准", "住宿标准", "伙食补贴", "市内交通", "借款与预付", "发票与凭证",
                     "报销流程", "费用审核", "违规处理", "附则"],
        "nouns": ["出差申请单", "机票", "火车票", "住宿费", "伙食补贴", "市内交通费", "差旅借款", "增值税发票", "行程单",
                  "报销单", "超标费用", "会议费", "业务招待费", "改签费", "退票费", "差旅预算"],
        "roles": ["申请人", "部门负责人", "财务部", "行政部", "预算管理员", "分管副总"],
        "qa": [
            ("出差住宿标准是多少", "差旅 住宿标准", "一线城市住宿标准为每晚六百元以内，其他城市为每晚四百元以内，超出部分需部门负责人审批。",
             "根据《员工差旅报销制度》，一线城市住宿每晚 600 元以内、其他城市 400 元以内，超出部分需部门负责人审批。"),
            ("出差补贴怎么算", "差旅 伙食补贴 标准", "伙食补贴按自然日计算，每天一百元，当天往返的出差按半天计算。",
             "根据《员工差旅报销制度》，伙食补贴按自然日每天 100 元，当天往返按半天计算。"),
            ("出差回来多久内要报销", "差旅 报销 时限", "差旅费用应当在出差结束后十五个工作日内提交报销，逾期需书面说明原因。",
             "根据《员工差旅报销制度》，出差结束后 15 个工作日内要提交报销，逾期需要书面说明原因。"),
            ("出差可以坐高铁一等座吗", "差旅 交通工具 高铁 座位", "员工乘坐高铁默认二等座，总监及以上或单程超过五小时的可以乘坐一等座。",
             "根据《员工差旅报销制度》，高铁默认二等座，总监及以上或单程超过 5 小时可以坐一等座。"),
            ("出差打车费能报销吗", "差旅 市内交通 出租车", "出差期间市内交通凭行程单报销，夜间二十二点以后可以乘坐出租车。",
             "根据《员工差旅报销制度》，出差期间市内交通凭行程单报销，晚上 22 点以后可以打车。"),
        ],
        "long": [("把出差从申请到报销的完整流程和每一步要准备的材料都列出来", "差旅 申请 报销 流程 材料")],
        "steps": ["在审批系统填写出差申请单，写明出差事由、地点、天数和预算", "部门负责人审批通过后，由行政部统一预订机票、火车票和酒店",
                  "需要借款的，在出发前三个工作日提交差旅借款申请并注明还款方式", "出差途中保留全部发票和行程单，抬头必须是公司全称",
                  "住宿超出标准的，当天在系统里补充说明超标原因并上传审批截图", "回来后十五个工作日内整理报销单，按交通、住宿、补贴分类粘贴票据",
                  "财务部初审票据的真实性和合规性，有问题的一次性退回补正", "复核通过后费用打入工资卡，借款部分自动冲销",
                  "超标费用未获审批的，由申请人自行承担"],
    },
    "prod_change": {
        "doc": "生产变更管理规范.md", "doc_title": "生产变更管理规范",
        "handbook": "生产变更与发布手册.md", "handbook_title": "生产变更与发布手册",
        "chapters": ["总则", "变更分类", "变更申请", "变更评审", "变更窗口", "变更执行", "回滚管理", "紧急变更", "封网管理",
                     "变更验证", "监督检查", "附则"],
        "nouns": ["变更工单", "变更方案", "回滚方案", "评审记录", "变更窗口", "灰度发布", "配置变更", "数据库变更", "网络变更",
                  "紧急修复", "封网申请", "验证报告", "变更日志", "值班安排", "发布清单", "影响评估"],
        "roles": ["变更申请人", "变更评审人", "值班负责人", "运维团队", "质量保障团队", "技术委员会"],
        "qa": [
            ("生产环境变更要走什么流程", "生产变更 流程 工单", "生产变更须在变更平台提交工单，经评审通过后在每周二、周四的变更窗口执行。",
             "根据《生产变更管理规范》，生产变更要在变更平台提交工单，评审通过后在每周二、周四的变更窗口执行。"),
            ("紧急变更怎么审批", "紧急变更 审批", "紧急变更可先电话报备值班负责人，执行后二十四小时内补齐工单和评审记录。",
             "根据《生产变更管理规范》，紧急变更先电话报备值班负责人，执行后 24 小时内补齐工单和评审记录。"),
            ("变更失败要怎么回滚", "变更 失败 回滚", "每个变更工单必须附回滚方案，执行失败时由执行人按方案回滚并通知评审人。",
             "根据《生产变更管理规范》，执行失败时由执行人按工单附带的回滚方案回滚，并通知评审人。"),
            ("变更窗口是什么时候", "变更窗口 时间", "常规变更窗口为每周二、周四晚上二十点到二十三点。",
             "根据《生产变更管理规范》，常规变更窗口是每周二、周四晚上 20 点到 23 点。"),
            ("节假日能做生产变更吗", "节假日 封网 变更", "法定节假日前后各一天为封网期，除紧急修复外不安排变更。",
             "根据《生产变更管理规范》，法定节假日前后各一天封网，除紧急修复外不安排变更。"),
        ],
        "long": [("把生产变更从提单到关单的完整步骤和注意事项都列出来", "生产变更 完整步骤 注意事项")],
        "steps": ["在变更平台填写变更工单，写明变更内容、影响范围、执行人和回滚方案", "提交评审，评审人确认风险等级、验证方案和回滚条件",
                  "评审通过后预约变更窗口，常规变更只能排在每周二、周四晚上", "变更前一天在群里发布变更通知，并确认值班人员到位",
                  "执行时按方案逐步操作，每一步完成后记录结果和时间", "先灰度一小部分实例，观察关键指标十五分钟无异常再全量",
                  "出现异常立即按回滚方案回滚，并同步评审人和值班负责人", "变更完成后执行验证用例，填写验证报告",
                  "验证通过后在工单里提交关单申请，附上执行记录"],
    },
    "vpn_account": {
        "doc": "IT 服务台 FAQ.md", "doc_title": "IT 服务台 FAQ",
        "handbook": "IT 账号与 VPN 使用手册.md", "handbook_title": "IT 账号与 VPN 使用手册",
        "chapters": ["总则", "账号开通", "账号权限", "密码管理", "手机令牌", "VPN 接入", "终端要求", "外包人员账号", "账号变更",
                     "账号注销", "违规处理", "附则"],
        "nouns": ["域账号", "企业邮箱账号", "VPN 账号", "手机令牌", "登录密码", "访问权限", "共享目录", "办公终端", "客户端证书",
                  "外包账号", "临时账号", "权限申请单", "账号回收单", "登录日志", "堡垒机账号", "无线网络账号"],
        "roles": ["申请人", "部门负责人", "IT 服务台", "信息安全部", "系统管理员", "对接人"],
        "qa": [
            ("VPN 怎么开通", "VPN 开通", "VPN 账号在 IT 服务台自助开通，首次登录需要绑定手机令牌。",
             "根据《IT 服务台 FAQ》，VPN 账号在 IT 服务台自助开通，首次登录需要绑定手机令牌。"),
            ("VPN 连不上怎么办", "VPN 连接失败", "VPN 连接失败时先检查客户端版本，仍无法连接的在服务台提交故障单。",
             "根据《IT 服务台 FAQ》，VPN 连不上先检查客户端版本，还不行就在服务台提交故障单。"),
            ("域账号密码过期了怎么重置", "域账号 密码 重置", "域账号密码每九十天过期，可以在自助门户通过手机令牌重置。",
             "根据《IT 服务台 FAQ》，域账号密码每 90 天过期，可以在自助门户用手机令牌重置。"),
            ("手机令牌换手机了怎么办", "手机令牌 换手机 绑定", "更换手机后需在服务台解绑旧令牌，再在新手机上重新绑定。",
             "根据《IT 服务台 FAQ》，换手机后先在服务台解绑旧令牌，再在新手机上重新绑定。"),
            ("外包同事能申请 VPN 吗", "外包 VPN 申请", "外包人员的 VPN 账号由对接部门负责人申请，有效期不超过三个月。",
             "根据《IT 服务台 FAQ》，外包同事的 VPN 由对接部门负责人申请，有效期不超过 3 个月。"),
        ],
        "long": [("把 VPN 从申请开通到日常使用的完整步骤和注意事项详细写一遍", "VPN 开通 使用 步骤 注意事项")],
        "steps": ["登录 IT 服务台自助门户，选择开通 VPN 并填写使用原因", "部门负责人审批通过后，系统自动创建 VPN 账号并发送通知",
                  "在办公终端上安装公司指定版本的 VPN 客户端", "首次登录时按提示绑定手机令牌，绑定后才能使用动态口令",
                  "每次连接输入域账号、密码和令牌上的动态口令", "连接后只能访问已授权的内网系统，访问其他系统需要另行申请权限",
                  "不使用时及时断开连接，连续空闲半小时会自动断开", "域账号密码每九十天过期，过期前在自助门户修改",
                  "离职或调岗前由对接人提交账号回收单"],
    },
    "onboarding": {
        "doc": "新人入职指南.docx", "doc_title": "新人入职指南",
        "handbook": "员工手册.pdf", "handbook_title": "员工手册",
        "chapters": ["总则", "入职准备", "报到手续", "试用期管理", "导师制度", "办公设施", "工作时间", "培训安排", "行为规范",
                     "沟通协作", "转正评估", "附则"],
        "nouns": ["入职材料", "劳动合同", "工牌", "办公电脑", "导师计划", "试用期目标", "培训课程", "打卡记录", "员工档案",
                  "转正申请", "工位安排", "内部通讯录", "新人手册", "保密协议", "入职体检报告", "岗位说明书"],
        "roles": ["新员工", "导师", "部门负责人", "人力资源部", "行政部", "IT 服务台"],
        "qa": [
            ("新人入职第一周要做什么", "入职 第一周 安排", "入职第一周完成账号开通、安全培训和导师见面，并在周五前提交试用期目标。",
             "根据《新人入职指南》，第一周要完成账号开通、安全培训和导师见面，周五前提交试用期目标。"),
            ("入职要带哪些材料", "入职 材料", "入职当天需携带身份证原件、学历证明、离职证明和银行卡信息。",
             "根据《新人入职指南》，入职当天带身份证原件、学历证明、离职证明和银行卡信息。"),
            ("试用期多长", "试用期 时长", "试用期一般为三个月，表现优秀的可以申请提前转正。",
             "根据《新人入职指南》，试用期一般三个月，表现优秀的可以申请提前转正。"),
            ("工牌在哪里领", "工牌 领取", "工牌在行政前台领取，入职当天由导师陪同办理。",
             "根据《新人入职指南》，工牌在行政前台领取，入职当天由导师陪同办理。"),
            ("新人电脑什么时候发", "新人 办公电脑 发放", "办公电脑在入职当天由 IT 服务台发放，领取时需在交接单上签字。",
             "根据《新人入职指南》，办公电脑入职当天由 IT 服务台发放，领取时在交接单上签字。"),
        ],
        "long": [("把新人入职第一个月要办的事情按顺序完整列出来，每一项都写清楚", "入职 第一个月 事项 顺序")],
        "steps": ["入职当天带齐身份证原件、学历证明和离职证明到人力资源部报到", "签订劳动合同和保密协议，录入员工档案",
                  "在行政前台领取工牌，导师陪同熟悉办公区域和工位", "到 IT 服务台领取办公电脑，开通域账号和企业邮箱",
                  "第一周参加信息安全培训和新人培训课程，完成线上考试", "和导师约第一次面谈，明确岗位职责和试用期目标",
                  "第二周起参与团队例会，在导师指导下承担第一项工作任务", "每周五提交周报，导师给出书面反馈",
                  "月底和部门负责人做一次阶段沟通，调整后续目标"],
    },
    "infosec": {
        "doc": "信息安全管理办法.pdf", "doc_title": "信息安全管理办法",
        "handbook": "信息安全管理手册.pdf", "handbook_title": "信息安全管理手册",
        "chapters": ["总则", "信息分类", "账号与口令", "终端安全", "邮件安全", "数据存储", "数据传输", "移动介质", "设备丢失处理",
                     "安全事件报告", "监督检查", "附则"],
        "nouns": ["客户数据", "内部文档", "办公电脑", "移动存储介质", "外部邮件", "共享链接", "访问日志", "安全补丁", "杀毒软件",
                  "远程桌面", "打印文件", "加密文件", "安全事件", "外来设备", "源代码", "会议录音"],
        "roles": ["员工", "部门负责人", "信息安全部", "IT 服务台", "数据所有者", "系统管理员"],
        "qa": [
            ("公司电脑丢了怎么处理", "办公设备 丢失 处理", "办公设备丢失须在两小时内报告信息安全部，并配合远程锁定和数据擦除。",
             "根据《信息安全管理办法》，电脑丢失要在 2 小时内报告信息安全部，并配合远程锁定和数据擦除。"),
            ("能用个人网盘传公司文件吗", "个人网盘 公司文件", "禁止使用个人网盘存储或传输公司文件，应当使用公司文档平台。",
             "根据《信息安全管理办法》，不能用个人网盘存储或传输公司文件，要用公司文档平台。"),
            ("收到可疑邮件怎么办", "可疑邮件 处理", "收到可疑邮件不要点击链接或附件，应当转发给信息安全部并删除。",
             "根据《信息安全管理办法》，可疑邮件不要点链接和附件，转发给信息安全部后删除。"),
            ("客户数据能拷到 U 盘吗", "客户数据 移动存储", "客户数据禁止拷贝到移动存储介质，确有需要的须经信息安全部审批并加密。",
             "根据《信息安全管理办法》，客户数据不能拷到 U 盘，确有需要须经信息安全部审批并加密。"),
            ("离开工位要锁屏吗", "离开工位 锁屏", "离开工位须锁定电脑屏幕，连续五分钟无操作自动锁屏。",
             "根据《信息安全管理办法》，离开工位必须锁屏，五分钟无操作会自动锁屏。"),
        ],
        "long": [("把办公设备丢失后的完整处理流程和每个环节的注意事项都列出来", "办公设备 丢失 处理流程 注意事项")],
        "steps": ["发现设备丢失后两小时内电话报告信息安全部，说明时间、地点和设备编号", "信息安全部登记事件并通知 IT 服务台远程锁定设备",
                  "立即修改域账号、企业邮箱和业务系统的登录密码", "数据所有者评估设备上存储的数据类型和敏感程度",
                  "涉及客户数据的，信息安全部启动数据擦除并评估是否需要告知客户", "当事人在一个工作日内提交书面情况说明",
                  "公共场所丢失的，同时向当地公安机关报案并保留回执", "IT 服务台为当事人配发备用设备，恢复必要的工作环境",
                  "事件处理结束后由信息安全部出具复盘报告"],
    },
}

KB_SYSTEM_DEPTS = ["研发", "销售", "行政"]

GAP_TOPICS: dict[str, list[tuple[str, str]]] = {
    "annual_leave": [
        ("去年没休完的年假能结转到今年吗", "年假 结转"), ("年假结转有没有天数上限", "年假 结转 上限"),
        ("加班调休最晚什么时候要用掉", "调休 有效期"), ("调休和年假哪个先扣", "调休 年假 扣减顺序"),
        ("没休的年假可以折算成工资吗", "年假 折算 工资"), ("入职不满一年有年假吗", "入职 不满一年 年假"),
        ("周末加班能换几天调休", "周末加班 调休 天数"),
    ],
    "overseas_travel": [
        ("去新加坡出差签证谁来办", "海外出差 签证"), ("海外出差要买什么保险", "海外出差 保险"),
        ("在国外刷卡的外币消费怎么报销", "外币 报销"), ("海外出差的每日补贴标准是多少", "海外出差 补贴 标准"),
        ("外币报销按哪天的汇率换算", "外币 汇率 换算"), ("出国出差需要提前多久申请", "出国 出差 申请 提前"),
        ("海外出差的机票能订商务舱吗", "海外出差 机票 舱位"),
    ],
    "gpu_quota": [
        ("训练模型要申请 GPU 资源找谁", "GPU 资源 申请"), ("GPU 配额用完了怎么扩容", "GPU 配额 扩容"),
        ("怎么申请 A100 的算力", "A100 算力 申请"), ("团队的算力预算怎么查", "算力 预算 查询"),
        ("临时需要多卡训练要走什么审批", "多卡训练 审批"), ("GPU 机器能申请长期独占吗", "GPU 独占 申请"),
    ],
    "stock_option": [
        ("期权什么时候可以行权", "期权 行权 时间"), ("期权行权要交多少个税", "期权 行权 个税"),
        ("离职后没行权的期权怎么处理", "离职 期权 处理"), ("期权行权的钱从哪里付", "期权 行权 付款"),
        ("期权个税可以分期缴纳吗", "期权 个税 分期"), ("怎么查自己授予了多少期权", "期权 授予 查询"),
    ],
}

GAP_ANSWERS: dict[str, list[str]] = {
    "unknown": [
        "知识库里没有找到关于这个问题的规定，建议直接咨询负责的部门。",
        "抱歉，现有的制度文档里没有涉及这个问题，我没法给出准确答复。",
        "检索到的文档都和这个问题无关，知识库里暂时没有相关说明。",
    ],
    "vague": [
        "一般会有相关规定，具体要再确认。",
        "这类情况通常有对应的流程，具体标准可能因部门而异，建议再核实一下。",
        "应该是可以办理的，不过具体要求要看最新的规定。",
    ],
    "deflect": [
        "这个问题请联系人工服务台处理。",
        "建议您直接提交工单，由相关同事给您答复。",
        "这类问题请转给人力资源部或对口部门咨询。",
    ],
}

FULLTEXT_QUESTIONS = [
    "请把《{title}》全文调出来，逐章列出要点，一章都不要漏",
    "我要通读《{title}》，把全文给我，并按章节整理要点",
    "把《{title}》的全文原文调出来，每一章都概括一下",
    "把《{title}》从第一章到最后一章全文过一遍，列出每章要点",
]

# ---------------------------------------------------------------------------
# Document generation.
# ---------------------------------------------------------------------------

_CLAUSES = [
    "{r}办理{n}相关事项时，应当在{d}个工作日内完成登记，并在系统中保留审批记录。",
    "{n}由{r}提出申请，经{r2}审核同意后方可执行，未经审核不得先行处理。",
    "涉及{n}的调整，{r}应当提前告知{r2}，说明原因、影响范围和预计完成时间。",
    "{r2}{c}对{n}的执行情况进行抽查，发现问题的，责令{r}限期整改。",
    "因特殊情况无法按规定办理{n}的，{r}应当书面说明理由，报{r2}批准后另行处理。",
    "{n}的原始材料由{r}妥善保管，保管期限不少于三年，期间不得擅自销毁。",
    "{r}对{n}的真实性负责，提供虚假材料的，按公司相关制度追究责任。",
    "{n}办理完毕后，{r2}应当在{d}个工作日内向{r}反馈结果。",
    "{r}首次办理{n}前，应当阅读本章规定，必要时向{r2}咨询。",
    "{n}的标准每年由{r2}评估一次，调整后的标准自公布之日起执行。",
    "{r2}应当建立{n}台账，{c}汇总并报送分管负责人。",
    "对{n}有异议的，{r}可以在收到结果后{d}个工作日内向{r2}申请复核。",
    "{n}涉及多个部门的，由{r2}牵头协调，{r}配合提供所需信息。",
    "{r}变更{n}的，应当重新履行审批手续，原审批结果同时失效。",
    "{n}的办理进度可以在内部系统中查询，{r}应当及时关注并补充材料。",
    "{r2}发现{n}存在明显不合理之处的，有权退回并要求{r}说明情况。",
    "{n}办理过程中产生的沟通记录，{r}应当随同申请材料一并归档。",
    "同一事项的{n}不得拆分办理，{r}拆分规避审批的，{r2}应当予以纠正。",
    "{r}应当按照{r2}发布的模板填写{n}，内容不完整的视为未提交。",
    "{n}超出本制度规定范围的，须经{r2}专项审批后执行。",
    "{r2}应当{c}对{n}进行复盘，形成书面总结并通报{r}。",
    "新入职或调岗的{r}，由{r2}负责讲解{n}的办理要求。",
    "{n}相关的系统权限由{r2}统一分配，{r}不得转借他人使用。",
    "{r}离职或调岗前，应当完成名下{n}的交接，交接清单由{r2}确认。",
    "{n}的办理时限自材料齐全之日起计算，材料不全的由{r2}一次性告知{r}补正。",
    "{r2}对{n}的审核意见应当明确具体，不得仅填写同意或不同意。",
    "{n}出现重大偏差的，{r}应当立即报告{r2}，并同步采取补救措施。",
    "{r}可以委托同部门同事代为办理{n}，但须在申请材料中注明委托关系。",
    "与{n}有关的费用由{r}所在部门承担，纳入部门年度预算管理。",
    "{r2}可以根据业务需要，对{n}的办理流程提出优化建议，经批准后实施。",
    "{r}对{n}的办理要求不清楚的，可以向{r2}提出书面咨询，{r2}应当在{d}个工作日内答复。",
    "{n}的审批权限按金额和影响范围分级设置，{r}不得越级报批，{r2}不得越权审批。",
    "{r2}应当在内部门户公开{n}的办理指引，并在规则调整后及时更新。",
    "{n}纳入{r}所在部门的年度目标考核，考核结果由{r2}汇总后反馈。",
    "{r}在办理{n}时发现制度存在漏洞的，应当向{r2}报告，不得利用漏洞谋取不当利益。",
    "{n}办理中需要外部单位配合的，由{r2}统一对接，{r}不得自行对外承诺。",
    "{r2}{c}向管理层报告{n}的整体情况，重大事项随时报告。",
    "{r}对{n}的办理结果满意度可以在系统中评价，{r2}据此改进服务。",
    "{n}的历史记录保留在系统中，{r}可以随时查询本人的办理情况。",
    "{r}不得以任何理由要求{r2}在{n}的审核中降低标准或者简化必要环节。",
]
_SUPPLEMENTS = [
    "具体办理细则另行制定。", "本条所称工作日不含法定节假日。", "相关表单可以在内部门户下载。", "执行中遇到的问题应当及时反馈。",
    "审批记录在系统中保存备查。", "与上级规定不一致的，以上级规定为准。", "必要时可以组织相关部门会商。", "办理结果抄送相关负责人。",
    "逾期未处理的视为自动撤回。", "情节严重的纳入年度考核。", "未尽事宜由归口部门解释。", "确需例外处理的应当留存书面依据。",
    "相关人员应当予以配合。", "处理过程应当保持记录完整。", "对外口径由归口部门统一。",
]
_DAYS = ["三", "五", "七", "十", "十五"]
_CYCLES = ["每月", "每季度", "每半年", "每年"]

KB_DOC_RANGE = (9300, 10000)  # content length of one knowledge base document
FULLTEXT_RANGE = (28000, 31000)  # serialized length of a get_document result


def _seed(name: str) -> int:
    return zlib.crc32(name.encode("utf-8"))


def _articles(topic: dict, rng: random.Random) -> list[str]:
    """Unique articles for a topic: each (clause, noun) pair is used at most once."""
    out = []
    for ci, clause in enumerate(_CLAUSES):
        for noun in topic["nouns"]:
            r, r2 = rng.sample(topic["roles"], 2)
            out.append(clause.format(n=noun, r=r, r2=r2, d=rng.choice(_DAYS), c=rng.choice(_CYCLES)) + rng.choice(_SUPPLEMENTS))
    rng.shuffle(out)
    return out


def _render(title: str, chapter_titles: list[str], chapters: list[list[str]]) -> str:
    lines = [f"《{title}》"]
    k = 0
    for i, (ct, arts) in enumerate(zip(chapter_titles, chapters)):
        lines.append(f"第{cn_number(i + 1)}章 {ct}")
        for a in arts:
            k += 1
            lines.append(f"第{cn_number(k)}条 {a}")
    return "\n".join(lines)


def _build(topic: dict, title: str, n_chapters: int, measure, target: int) -> tuple[str, list[list[str]]]:
    rng = random.Random(_seed(title))
    pool = _articles(topic, rng)
    titles = topic["chapters"][:n_chapters]
    chapters: list[list[str]] = [[] for _ in titles]
    chapters[1].extend(fact for _, _, fact, _ in topic["qa"])
    i = 0
    text = _render(title, titles, chapters)
    while measure(text) < target:
        chapters[i % len(chapters)].append(pool.pop())
        i += 1
        text = _render(title, titles, chapters)
    return text, chapters


@functools.lru_cache(maxsize=None)
def kb_document(topic_key: str) -> str:
    """Full text of the topic's knowledge base document, 9300 to 10000 characters."""
    topic = KB_TOPICS[topic_key]
    text, _ = _build(topic, topic["doc_title"], 6, len, 9550)
    lo, hi = KB_DOC_RANGE
    if not lo <= len(text) <= hi:  # pragma: no cover - guarded by tests
        raise AssertionError(f"knowledge base document out of range: {len(text)}")
    return text


def _fulltext_dict(topic: dict, text: str) -> dict:
    return {"doc": topic["handbook"], "title": topic["handbook_title"], "chapters": len(topic["chapters"]), "content": text}


@functools.lru_cache(maxsize=None)
def _fulltext(topic_key: str) -> tuple[str, tuple[tuple[str, ...], ...]]:
    topic = KB_TOPICS[topic_key]
    text, chapters = _build(topic, topic["handbook_title"], len(topic["chapters"]),
                            lambda t: len(json.dumps(_fulltext_dict(topic, t), ensure_ascii=False)), 29400)
    return text, tuple(tuple(c) for c in chapters)


def fulltext_result(topic_key: str) -> dict:
    """get_document result for the topic's handbook: 12 chapters, 28000 to 31000 characters once serialized."""
    topic = KB_TOPICS[topic_key]
    text, _ = _fulltext(topic_key)
    return _fulltext_dict(topic, text)


def fulltext_summary(topic_key: str) -> str:
    """One line per chapter, covering every chapter of the handbook."""
    topic = KB_TOPICS[topic_key]
    _, chapters = _fulltext(topic_key)
    lines = [f"《{topic['handbook_title']}》共{cn_number(len(chapters))}章，各章要点如下："]
    for i, (ct, arts) in enumerate(zip(topic["chapters"], chapters)):
        body = "".join(arts)
        nouns = [n for n in topic["nouns"] if n in body][:3] or [ct]
        lines.append(f"第{cn_number(i + 1)}章 {ct}：共{cn_number(len(arts))}条，规定了{'、'.join(nouns)}等事项的办理要求和责任分工。")
    return "\n".join(lines)


def truncated_answer(topic_key: str, limit: int) -> str:
    """A complete-procedure answer cut off at `limit` characters, mid-sentence."""
    topic = KB_TOPICS[topic_key]
    full = ("完整步骤如下：" + "".join(f"{cn_number(i + 1)}、{s}；" for i, s in enumerate(topic["steps"]))
            + "需要特别注意的是：" + "".join(fact for _, _, fact, _ in topic["qa"]))
    text = full[:limit]
    while text and text[-1] in "。？！?!.；，、：":
        text = text[:-1]
    return text


def all_texts() -> list[str]:
    """Every literal string in this module that can be reported, for leak and masking checks."""
    out: list[str] = []

    def walk(v):
        if isinstance(v, str):
            out.append(v)
        elif isinstance(v, dict):
            for x in v.values():
                walk(x)
        elif isinstance(v, (list, tuple)):
            for x in v:
                walk(x)

    for v in (ITEMS, CITIES, DISTRICTS, STREETS, INTENTS, TONES, ORDER_LOOKUP_FAILED, [s for _, s in ORDER_STATUSES],
              _TRACK_EVENTS, _CHAT_USER, _CHAT_AGENT, _COLORS, _SPECS, SHIPMENT_QUESTIONS, REDIRECT_QUESTIONS,
              LOGISTICS_REPLIES, LOGISTICS_FAILED, REDIRECT_REPLIES, KB_TOPICS, KB_SYSTEM_DEPTS, GAP_TOPICS, GAP_ANSWERS, FULLTEXT_QUESTIONS,
              _CLAUSES, _SUPPLEMENTS):
        walk(v)
    return out
