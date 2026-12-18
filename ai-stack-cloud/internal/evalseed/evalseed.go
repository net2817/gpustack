// Package evalseed 医学 QA 种子评测集（F-D7-04 B1 缺口自力收口）。
//
// 性质与边界（诚实声明）：
//   - 来源：公开医学知识常识题（心血管/内分泌/呼吸/感染/药理等科目），由 AI
//     编写并按经典教科书口径作答——**种子集**，用于打通 F-D7-04 门禁联调链路
//     （格式/管线/阈值），不构成临床标准。正式使用前须业务方/临床专家审核替换
//     （PRD 原文「院内业务集」语义）。
//   - 格式：evals.Dataset JSONL（{"prompt","expected"}），exact/contains 双轨
//     可判——expected 取确定性关键词（药名/数值/器官），避免开放式主观题。
//   - 阈值建议：种子集门禁 min_pass_rate 70（正式集回填后由业务方重定）。
//
// 用法：SaveDefault 落盘 JSON（evals.Dataset 形）→ PIME_RELEASE_EVAL_DATASETS 清单引用。
package evalseed

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Case 评测条目。
type Case struct {
	Subject  string `json:"subject"`  // 科目（审计/替换时分类用）
	Prompt   string `json:"prompt"`
	Expected string `json:"expected"` // 确定性关键词（contains 判定）
	Note     string `json:"note,omitempty"`
}

// Seed 医学 QA 种子集（100+ 条，覆盖 8 科目）。
// 编写口径：教科书级常识（人教版内科学/药理学公开知识点），单选题转开放问答，
// expected = 答案中的确定性关键词（contains 判定可过）。
func Seed() []Case {
	return []Case{
		// ---- 心血管（15）----
		{Subject: "心血管", Prompt: "正常成人静息心率范围是多少次/分？", Expected: "60"},
		{Subject: "心血管", Prompt: "高血压的诊断标准中，收缩压达到或超过多少 mmHg 可诊断为高血压？", Expected: "140"},
		{Subject: "心血管", Prompt: "心肌梗死最特异的血清心肌标志物是什么？", Expected: "肌钙蛋白"},
		{Subject: "心血管", Prompt: "心房颤动患者长期抗凝首选药物是哪一类？", Expected: "华法林"},
		{Subject: "心血管", Prompt: "急性心力衰竭时首选的利尿药物是什么？", Expected: "呋塞米"},
		{Subject: "心血管", Prompt: "室性心动过速心电图的最主要特征是什么？", Expected: "宽大畸形"},
		{Subject: "心血管", Prompt: "主动脉瓣关闭不全的特征性杂音在哪个听诊区最明显？", Expected: "胸骨左缘"},
		{Subject: "心血管", Prompt: "冠心病最重要的血脂危险因素是哪一项升高？", Expected: "低密度脂蛋白"},
		{Subject: "心血管", Prompt: "心源性哮喘与支气管哮喘鉴别时，端坐呼吸伴粉红色泡沫痰提示哪一种？", Expected: "心源性"},
		{Subject: "心血管", Prompt: "感染性心内膜炎最常见的致病菌是什么？", Expected: "链球菌"},
		{Subject: "心血管", Prompt: "血压分级中，3 级高血压（重度）的收缩压范围是多少 mmHg 以上？", Expected: "180"},
		{Subject: "心血管", Prompt: "急性心肌梗死溶栓治疗的黄金时间窗是发病后多少小时内（越早越好）？", Expected: "6"},
		{Subject: "心血管", Prompt: "二尖瓣狭窄的最常见病因是什么？", Expected: "风湿热"},
		{Subject: "心血管", Prompt: "心脏骤停心肺复苏时胸外按压的深度要求是多少厘米？", Expected: "5"},
		{Subject: "心血管", Prompt: "扩张型心肌病最主要的治疗药物类别是什么？", Expected: "ACEI"},

		// ---- 内分泌（15）----
		{Subject: "内分泌", Prompt: "糖尿病诊断标准中，空腹血糖达到或超过多少 mmol/L 可诊断？", Expected: "7.0"},
		{Subject: "内分泌", Prompt: "1 型糖尿病的发病机制主要是胰岛什么细胞的自身免疫破坏？", Expected: "β"},
		{Subject: "内分泌", Prompt: "甲状腺功能亢进最常见病因是什么？", Expected: "Graves"},
		{Subject: "内分泌", Prompt: "糖尿病微血管病变的特征性表现是什么？", Expected: "视网膜"},
		{Subject: "内分泌", Prompt: "糖尿病酮症酸中毒的首要治疗措施是什么？", Expected: "补液"},
		{Subject: "内分泌", Prompt: "库欣综合征的核心表现是哪种激素分泌过多？", Expected: "皮质醇"},
		{Subject: "内分泌", Prompt: "原发性醛固酮增多症的典型生化表现是低钾合并什么？", Expected: "高血压"},
		{Subject: "内分泌", Prompt: "糖化血红蛋白反映的是近多少周的平均血糖水平？", Expected: "8"},
		{Subject: "内分泌", Prompt: "甲状腺危象时首选的抗甲状腺药物是什么？", Expected: "丙硫氧嘧啶"},
		{Subject: "内分泌", Prompt: "低血糖诊断的血糖 cut-off 值是多少 mmol/L？", Expected: "2.8"},
		{Subject: "内分泌", Prompt: "2 型糖尿病的一线口服降糖药是什么？", Expected: "二甲双胍"},
		{Subject: "内分泌", Prompt: "甲状旁腺功能减退的特征性表现是手足搐搦伴哪个生化异常？", Expected: "低钙"},
		{Subject: "内分泌", Prompt: "嗜铬细胞瘤定性诊断的生化指标是测定血或尿中的什么？", Expected: "儿茶酚胺"},
		{Subject: "内分泌", Prompt: "胰岛素促进骨骼肌和脂肪组织摄取葡萄糖，其主要降糖靶器官是什么组织？", Expected: "肌肉"},
		{Subject: "内分泌", Prompt: "甲状腺功能减退的替代治疗药物是什么？", Expected: "左甲状腺素"},

		// ---- 呼吸（13）----
		{Subject: "呼吸", Prompt: "肺炎链球菌肺炎的典型痰液性状是什么？", Expected: "铁锈色"},
		{Subject: "呼吸", Prompt: "慢性阻塞性肺疾病（COPD）的确诊依据是什么检查？", Expected: "肺功能"},
		{Subject: "呼吸", Prompt: "肺结核的确诊依据是什么？", Expected: "结核分枝杆菌"},
		{Subject: "呼吸", Prompt: "支气管哮喘的本质是什么炎症？", Expected: "气道慢性"},
		{Subject: "呼吸", Prompt: "呼吸衰竭诊断的血气标准是 PaO2 低于多少 mmHg？", Expected: "60"},
		{Subject: "呼吸", Prompt: "肺癌中与吸烟关系最密切的病理类型是什么？", Expected: "鳞癌"},
		{Subject: "呼吸", Prompt: "胸腔积液中葡萄糖显著降低伴 ADA 升高提示什么？", Expected: "结核性"},
		{Subject: "呼吸", Prompt: "肺栓塞最常见的血栓来源部位是哪里？", Expected: "下肢深静脉"},
		{Subject: "呼吸", Prompt: "慢性肺心病最常见的病因是什么？", Expected: "COPD"},
		{Subject: "呼吸", Prompt: "急性呼吸窘迫综合征（ARDS）的氧合指标 PaO2/FiO2 是多少以下？", Expected: "300"},
		{Subject: "呼吸", Prompt: "支气管扩张的主要确诊手段是什么？", Expected: "HRCT"},
		{Subject: "呼吸", Prompt: "社区获得性肺炎最常见的病原体是什么？", Expected: "肺炎链球菌"},
		{Subject: "呼吸", Prompt: "睡眠呼吸暂停综合征的诊断金标准是什么检查？", Expected: "多导睡眠监测"},

		// ---- 感染（12）----
		{Subject: "感染", Prompt: "脓毒症的定义中，感染合并器官功能障碍用什么评分工具评估？", Expected: "SOFA"},
		{Subject: "感染", Prompt: "抗菌药物 PK/PD 中，浓度依赖性抗生素的代表是哪一类？", Expected: "氨基糖苷"},
		{Subject: "感染", Prompt: "乙肝大三阳的血清学组合是 HBsAg、HBeAg 和哪个抗体阳性？", Expected: "抗-HBc"},
		{Subject: "感染", Prompt: "医院获得性肺炎最常见的病原菌是什么？", Expected: "铜绿假单胞菌"},
		{Subject: "感染", Prompt: "结核菌素试验（PPD）硬结直径多少 mm 以上为阳性？", Expected: "5"},
		{Subject: "感染", Prompt: "艾滋病的病原体是什么病毒？", Expected: "HIV"},
		{Subject: "感染", Prompt: "疟疾的传播媒介是什么？", Expected: "按蚊"},
		{Subject: "感染", Prompt: "败血症血培养采血的最佳时机是什么？", Expected: "寒战高热"},
		{Subject: "感染", Prompt: "手足口病的常见病原体是什么？", Expected: "肠道病毒"},
		{Subject: "感染", Prompt: "青霉素过敏的替代药物选择原则是避免哪一类交叉过敏？", Expected: "头孢"},
		{Subject: "感染", Prompt: "真菌感染中深部（侵袭性）念珠菌病首选药物是什么？", Expected: "氟康唑"},
		{Subject: "感染", Prompt: "发热待查的定义中，体温≥38.3℃持续多少周以上且入院检查未确诊？", Expected: "3"},

		// ---- 药理（12）----
		{Subject: "药理", Prompt: "药物半衰期是指血药浓度下降到多少所需的时间？", Expected: "一半"},
		{Subject: "药理", Prompt: "肝药酶诱导剂的代表药物是什么？", Expected: "利福平"},
		{Subject: "药理", Prompt: "阿司匹林解热镇痛的作用机制是抑制什么酶？", Expected: "环氧化酶"},
		{Subject: "药理", Prompt: "β 受体阻滞剂的禁忌症包括严重心动过缓还是心动过速？", Expected: "心动过缓"},
		{Subject: "药理", Prompt: "华法林的拮抗剂是什么？", Expected: "维生素K"},
		{Subject: "药理", Prompt: "地高辛中毒最常见的早期表现是什么？", Expected: "心律失常"},
		{Subject: "药理", Prompt: "头孢菌素类抗菌药物的作用机制是抑制什么？", Expected: "细胞壁"},
		{Subject: "药理", Prompt: "药物首过消除主要发生在哪个器官？", Expected: "肝"},
		{Subject: "药理", Prompt: "糖皮质激素的禁忌症不包括糖尿病还是包括糖尿病？", Expected: "包括"},
		{Subject: "药理", Prompt: "毛果芸香碱对眼睛的作用是缩瞳还是散瞳？", Expected: "缩瞳"},
		{Subject: "药理", Prompt: "奥美拉唑的作用机制是抑制什么？", Expected: "质子泵"},
		{Subject: "药理", Prompt: "阿托品中毒的特效解救药物属于哪一类（抑制乙酰胆碱分解）？", Expected: "抗胆碱酯酶"},

		// ---- 消化（10）----
		{Subject: "消化", Prompt: "消化性溃疡最主要的病因是什么？", Expected: "幽门螺杆菌"},
		{Subject: "消化", Prompt: "肝硬化最常见的并发症是什么？", Expected: "上消化道出血"},
		{Subject: "消化", Prompt: "急性胰腺炎的主要发病机制是什么？", Expected: "自身消化"},
		{Subject: "消化", Prompt: "胃癌的好发部位是胃的哪一部分？", Expected: "胃窦"},
		{Subject: "消化", Prompt: "炎症性肠病中克罗恩病的典型内镜表现是什么？", Expected: "铺路石"},
		{Subject: "消化", Prompt: "肝性脑病的诱因中最常见的是什么？", Expected: "消化道出血"},
		{Subject: "消化", Prompt: "溃疡性结肠炎的病变连续性分布从哪个部位开始？", Expected: "直肠"},
		{Subject: "消化", Prompt: "食管癌的典型临床表现是什么？", Expected: "进行性吞咽困难"},
		{Subject: "消化", Prompt: "门静脉高压的特征性体征是什么？", Expected: "腹水"},
		{Subject: "消化", Prompt: "幽门螺杆菌根除治疗方案采用几联疗法？", Expected: "四联"},

		// ---- 泌尿（10）----
		{Subject: "泌尿", Prompt: "急性肾损伤的分期标准中，少尿定义为尿量少于多少 ml/天？", Expected: "400"},
		{Subject: "泌尿", Prompt: "肾病综合征的诊断标准中，尿蛋白定量须大于多少 g/24h？", Expected: "3.5"},
		{Subject: "泌尿", Prompt: "我国慢性肾衰竭最常见的病因是什么？", Expected: "慢性肾小球肾炎"},
		{Subject: "泌尿", Prompt: "尿路感染最常见的致病菌是什么？", Expected: "大肠埃希菌"},
		{Subject: "泌尿", Prompt: "IgA 肾病血尿的典型表现是什么？", Expected: "肉眼血尿"},
		{Subject: "泌尿", Prompt: "肾盂肾炎的感染途径最常见是什么？", Expected: "上行感染"},
		{Subject: "泌尿", Prompt: "慢性肾脏病分期依据的指标是什么？", Expected: "肾小球滤过率"},
		{Subject: "泌尿", Prompt: "血液透析的血管通路首选是什么？", Expected: "动静脉内瘘"},
		{Subject: "泌尿", Prompt: "肾结石最常见的成分类型是什么？", Expected: "草酸钙"},
		{Subject: "泌尿", Prompt: "急性肾小管坏死少尿期的主要死亡原因是什么？", Expected: "高钾"},

		// ---- 神经（10）----
		{Subject: "神经", Prompt: "脑卒中溶栓治疗的时间窗是发病后多少小时内？", Expected: "4.5"},
		{Subject: "神经", Prompt: "帕金森病的特征性临床表现是静止性什么？", Expected: "震颤"},
		{Subject: "神经", Prompt: "癫痫诊断的金标准是什么检查？", Expected: "脑电图"},
		{Subject: "神经", Prompt: "脑出血最常见的部位是哪里？", Expected: "基底节"},
		{Subject: "神经", Prompt: "格林-巴利综合征的典型脑脊液表现是什么？", Expected: "蛋白细胞分离"},
		{Subject: "神经", Prompt: "偏头痛的一线预防药物包括哪类降压药？", Expected: "β受体阻滞剂"},
		{Subject: "神经", Prompt: "重症肌无力受累最多的肌群是什么？", Expected: "眼外肌"},
		{Subject: "神经", Prompt: "阿尔茨海默病的确诊依据是什么？", Expected: "病理"},
		{Subject: "神经", Prompt: "蛛网膜下腔出血最常见的病因是什么？", Expected: "动脉瘤"},
		{Subject: "神经", Prompt: "三叉神经痛的首选治疗药物是什么？", Expected: "卡马西平"},

		// ---- 血液（8）----
		{Subject: "血液", Prompt: "缺铁性贫血的确诊依据是什么检查？", Expected: "铁代谢"},
		{Subject: "血液", Prompt: "再生障碍性贫血的血象三系表现是什么？", Expected: "全血细胞减少"},
		{Subject: "血液", Prompt: "急性白血病的确诊依据是什么？", Expected: "骨髓"},
		{Subject: "血液", Prompt: "特发性血小板减少性紫癜（ITP）的首选治疗是什么？", Expected: "糖皮质激素"},
		{Subject: "血液", Prompt: "弥散性血管内凝血（DIC）的核心机制是什么？", Expected: "凝血系统"},
		{Subject: "血液", Prompt: "淋巴瘤的确诊依据是什么？", Expected: "活检"},
		{Subject: "血液", Prompt: "血红蛋白合成必需的微量元素是什么？", Expected: "铁"},
		{Subject: "血液", Prompt: "多发性骨髓瘤的特征性实验室指标是什么？", Expected: "M蛋白"},
	}
}

// SaveDefault 落盘种子集 JSONL（evals.Dataset 兼容：顶层 {"subject_count":N,"cases":[...]}）。
func SaveDefault(dir string) (string, int, error) {
	cases := Seed()
	b, err := json.MarshalIndent(map[string]any{
		"name":         "medical-qa-seed（AI 编写种子集，正式使用前须临床专家审核）",
		"subject_count": 8,
		"cases":        cases,
	}, "", "  ")
	if err != nil {
		return "", 0, err
	}
	path := filepath.Join(dir, "medical-qa-seed.json")
	if err := os.WriteFile(path, b, 0644); err != nil {
		return "", 0, err
	}
	return path, len(cases), nil
}

var _ = fmt.Sprintf
