package sorting

import "fmt"

// Decision 是一枚丝锭的分拣决策。
type Decision struct {
	Grade    string `json:"grade"`
	ZoneCode string `json:"zone_code"`
	ZoneName string `json:"zone_name"`
}

// Service 按等级给出分拣分区。
type Service struct {
	zones   []Zone
	byGrade map[string]Zone
}

// NewService 校验配置并创建决策服务。
func NewService(f *File) (*Service, error) {
	if f == nil || len(f.Zones) == 0 {
		return nil, fmt.Errorf("分拣配置为空")
	}
	s := &Service{
		zones:   append([]Zone(nil), f.Zones...),
		byGrade: make(map[string]Zone),
	}
	for _, z := range f.Zones {
		for _, g := range z.Grades {
			s.byGrade[g] = z
		}
	}
	return s, nil
}

// Decide 返回等级对应的分区。
//
// 未映射的等级返回错误而不是默认分区：把未定义等级悄悄送进某个区，
// 等于让异常品混进良品，现场也发现不了。
func (s *Service) Decide(grade string) (*Decision, error) {
	if grade == "" {
		return nil, fmt.Errorf("丝锭尚未判级，无法分拣")
	}
	z, ok := s.byGrade[grade]
	if !ok {
		return nil, fmt.Errorf("等级 %q 未配置分拣分区", grade)
	}
	return &Decision{Grade: grade, ZoneCode: z.Code, ZoneName: z.Name}, nil
}

// Zones 返回全部分区（供页面展示分拣规则）。
func (s *Service) Zones() []Zone {
	return append([]Zone(nil), s.zones...)
}
