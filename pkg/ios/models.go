package ios

import "strings"

// ModelSpec describes display geometry and marketing name for an Apple iOS/iPadOS hardware identifier.
type ModelSpec struct {
	Name   string
	Width  int
	Height int
	Scale  int
}

var productTypeSpecs = map[string]ModelSpec{
	// iPhone 6 / 6s / 7 / 8 / SE (4.7" & 4" & 5.5")
	"iPhone7,2":  {Name: "iPhone 6", Width: 750, Height: 1334, Scale: 2},
	"iPhone7,1":  {Name: "iPhone 6 Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone8,1":  {Name: "iPhone 6s", Width: 750, Height: 1334, Scale: 2},
	"iPhone8,2":  {Name: "iPhone 6s Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone8,4":  {Name: "iPhone SE (1st generation)", Width: 640, Height: 1136, Scale: 2},
	"iPhone9,1":  {Name: "iPhone 7", Width: 750, Height: 1334, Scale: 2},
	"iPhone9,3":  {Name: "iPhone 7", Width: 750, Height: 1334, Scale: 2},
	"iPhone9,2":  {Name: "iPhone 7 Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone9,4":  {Name: "iPhone 7 Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone10,1": {Name: "iPhone 8", Width: 750, Height: 1334, Scale: 2},
	"iPhone10,4": {Name: "iPhone 8", Width: 750, Height: 1334, Scale: 2},
	"iPhone10,2": {Name: "iPhone 8 Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone10,5": {Name: "iPhone 8 Plus", Width: 1080, Height: 1920, Scale: 3},
	"iPhone10,3": {Name: "iPhone X", Width: 1125, Height: 2436, Scale: 3},
	"iPhone10,6": {Name: "iPhone X", Width: 1125, Height: 2436, Scale: 3},
	"iPhone11,8": {Name: "iPhone XR", Width: 828, Height: 1792, Scale: 2},
	"iPhone11,2": {Name: "iPhone XS", Width: 1125, Height: 2436, Scale: 3},
	"iPhone11,4": {Name: "iPhone XS Max", Width: 1242, Height: 2688, Scale: 3},
	"iPhone11,6": {Name: "iPhone XS Max", Width: 1242, Height: 2688, Scale: 3},
	"iPhone12,1": {Name: "iPhone 11", Width: 828, Height: 1792, Scale: 2},
	"iPhone12,3": {Name: "iPhone 11 Pro", Width: 1125, Height: 2436, Scale: 3},
	"iPhone12,5": {Name: "iPhone 11 Pro Max", Width: 1242, Height: 2688, Scale: 3},
	"iPhone12,8": {Name: "iPhone SE (2nd generation)", Width: 750, Height: 1334, Scale: 2},
	"iPhone13,1": {Name: "iPhone 12 mini", Width: 1080, Height: 2340, Scale: 3},
	"iPhone13,2": {Name: "iPhone 12", Width: 1170, Height: 2532, Scale: 3},
	"iPhone13,3": {Name: "iPhone 12 Pro", Width: 1170, Height: 2532, Scale: 3},
	"iPhone13,4": {Name: "iPhone 12 Pro Max", Width: 1284, Height: 2778, Scale: 3},
	"iPhone14,4": {Name: "iPhone 13 mini", Width: 1080, Height: 2340, Scale: 3},
	"iPhone14,5": {Name: "iPhone 13", Width: 1170, Height: 2532, Scale: 3},
	"iPhone14,2": {Name: "iPhone 13 Pro", Width: 1170, Height: 2532, Scale: 3},
	"iPhone14,3": {Name: "iPhone 13 Pro Max", Width: 1284, Height: 2778, Scale: 3},
	"iPhone14,6": {Name: "iPhone SE (3rd generation)", Width: 750, Height: 1334, Scale: 2},
	"iPhone14,7": {Name: "iPhone 14", Width: 1170, Height: 2532, Scale: 3},
	"iPhone14,8": {Name: "iPhone 14 Plus", Width: 1284, Height: 2778, Scale: 3},
	"iPhone15,2": {Name: "iPhone 14 Pro", Width: 1179, Height: 2556, Scale: 3},
	"iPhone15,3": {Name: "iPhone 14 Pro Max", Width: 1290, Height: 2796, Scale: 3},
	"iPhone15,4": {Name: "iPhone 15", Width: 1179, Height: 2556, Scale: 3},
	"iPhone15,5": {Name: "iPhone 15 Plus", Width: 1290, Height: 2796, Scale: 3},
	"iPhone16,1": {Name: "iPhone 15 Pro", Width: 1179, Height: 2556, Scale: 3},
	"iPhone16,2": {Name: "iPhone 15 Pro Max", Width: 1290, Height: 2796, Scale: 3},
	"iPhone17,3": {Name: "iPhone 16", Width: 1179, Height: 2556, Scale: 3},
	"iPhone17,4": {Name: "iPhone 16 Plus", Width: 1290, Height: 2796, Scale: 3},
	"iPhone17,1": {Name: "iPhone 16 Pro", Width: 1206, Height: 2622, Scale: 3},
	"iPhone17,2": {Name: "iPhone 16 Pro Max", Width: 1320, Height: 2868, Scale: 3},
	"iPhone17,5": {Name: "iPhone 16e", Width: 1170, Height: 2532, Scale: 3},
}

type nameHintRule struct {
	compactKey string
	spec       ModelSpec
}

var nameHintRules = []nameHintRule{
	{compactKey: "iphone16promax", spec: ModelSpec{Name: "iPhone 16 Pro Max", Width: 1320, Height: 2868, Scale: 3}},
	{compactKey: "iphone16pro", spec: ModelSpec{Name: "iPhone 16 Pro", Width: 1206, Height: 2622, Scale: 3}},
	{compactKey: "iphone16plus", spec: ModelSpec{Name: "iPhone 16 Plus", Width: 1290, Height: 2796, Scale: 3}},
	{compactKey: "iphone16", spec: ModelSpec{Name: "iPhone 16", Width: 1179, Height: 2556, Scale: 3}},
	{compactKey: "iphone15promax", spec: ModelSpec{Name: "iPhone 15 Pro Max", Width: 1290, Height: 2796, Scale: 3}},
	{compactKey: "iphone15pro", spec: ModelSpec{Name: "iPhone 15 Pro", Width: 1179, Height: 2556, Scale: 3}},
	{compactKey: "iphone15plus", spec: ModelSpec{Name: "iPhone 15 Plus", Width: 1290, Height: 2796, Scale: 3}},
	{compactKey: "iphone15", spec: ModelSpec{Name: "iPhone 15", Width: 1179, Height: 2556, Scale: 3}},
	{compactKey: "iphone14promax", spec: ModelSpec{Name: "iPhone 14 Pro Max", Width: 1290, Height: 2796, Scale: 3}},
	{compactKey: "iphone14pro", spec: ModelSpec{Name: "iPhone 14 Pro", Width: 1179, Height: 2556, Scale: 3}},
	{compactKey: "iphone14plus", spec: ModelSpec{Name: "iPhone 14 Plus", Width: 1284, Height: 2778, Scale: 3}},
	{compactKey: "iphone14", spec: ModelSpec{Name: "iPhone 14", Width: 1170, Height: 2532, Scale: 3}},
	{compactKey: "iphone13promax", spec: ModelSpec{Name: "iPhone 13 Pro Max", Width: 1284, Height: 2778, Scale: 3}},
	{compactKey: "iphone13pro", spec: ModelSpec{Name: "iPhone 13 Pro", Width: 1170, Height: 2532, Scale: 3}},
	{compactKey: "iphone13mini", spec: ModelSpec{Name: "iPhone 13 mini", Width: 1080, Height: 2340, Scale: 3}},
	{compactKey: "iphone13", spec: ModelSpec{Name: "iPhone 13", Width: 1170, Height: 2532, Scale: 3}},
	{compactKey: "iphone12promax", spec: ModelSpec{Name: "iPhone 12 Pro Max", Width: 1284, Height: 2778, Scale: 3}},
	{compactKey: "iphone12pro", spec: ModelSpec{Name: "iPhone 12 Pro", Width: 1170, Height: 2532, Scale: 3}},
	{compactKey: "iphone12mini", spec: ModelSpec{Name: "iPhone 12 mini", Width: 1080, Height: 2340, Scale: 3}},
	{compactKey: "iphone12", spec: ModelSpec{Name: "iPhone 12", Width: 1170, Height: 2532, Scale: 3}},
	{compactKey: "iphone11promax", spec: ModelSpec{Name: "iPhone 11 Pro Max", Width: 1242, Height: 2688, Scale: 3}},
	{compactKey: "iphone11pro", spec: ModelSpec{Name: "iPhone 11 Pro", Width: 1125, Height: 2436, Scale: 3}},
	{compactKey: "iphone11", spec: ModelSpec{Name: "iPhone 11", Width: 828, Height: 1792, Scale: 2}},
	{compactKey: "iphonexsmax", spec: ModelSpec{Name: "iPhone XS Max", Width: 1242, Height: 2688, Scale: 3}},
	{compactKey: "iphonexs", spec: ModelSpec{Name: "iPhone XS", Width: 1125, Height: 2436, Scale: 3}},
	{compactKey: "iphonexr", spec: ModelSpec{Name: "iPhone XR", Width: 828, Height: 1792, Scale: 2}},
	{compactKey: "iphonex", spec: ModelSpec{Name: "iPhone X", Width: 1125, Height: 2436, Scale: 3}},
	{compactKey: "iphone8plus", spec: ModelSpec{Name: "iPhone 8 Plus", Width: 1080, Height: 1920, Scale: 3}},
	{compactKey: "iphone8", spec: ModelSpec{Name: "iPhone 8", Width: 750, Height: 1334, Scale: 2}},
	{compactKey: "iphone7plus", spec: ModelSpec{Name: "iPhone 7 Plus", Width: 1080, Height: 1920, Scale: 3}},
	{compactKey: "iphone7", spec: ModelSpec{Name: "iPhone 7", Width: 750, Height: 1334, Scale: 2}},
	{compactKey: "iphone6splus", spec: ModelSpec{Name: "iPhone 6s Plus", Width: 1080, Height: 1920, Scale: 3}},
	{compactKey: "iphone6s", spec: ModelSpec{Name: "iPhone 6s", Width: 750, Height: 1334, Scale: 2}},
	{compactKey: "iphone6plus", spec: ModelSpec{Name: "iPhone 6 Plus", Width: 1080, Height: 1920, Scale: 3}},
	{compactKey: "iphone6", spec: ModelSpec{Name: "iPhone 6", Width: 750, Height: 1334, Scale: 2}},
	{compactKey: "iphonese", spec: ModelSpec{Name: "iPhone SE", Width: 750, Height: 1334, Scale: 2}},
}

// LookupIOSModel resolves a marketing model name, physical screen resolution, and Retina point scale
// from lockdownd ProductType (e.g. "iPhone8,1") and/or an xctrace device name hint (e.g. "iPhone6s").
func LookupIOSModel(productType string, nameHint string) ModelSpec {
	pt := strings.TrimSpace(productType)
	if spec, ok := productTypeSpecs[pt]; ok {
		return spec
	}
	for k, spec := range productTypeSpecs {
		if strings.EqualFold(k, pt) {
			return spec
		}
	}

	compactHint := compactAlphaNum(nameHint)
	for _, rule := range nameHintRules {
		if strings.Contains(compactHint, rule.compactKey) {
			return rule.spec
		}
	}

	if strings.HasPrefix(strings.ToLower(pt), "ipad") || strings.Contains(compactHint, "ipad") {
		name := strings.TrimSpace(nameHint)
		if name == "" {
			name = pt
		}
		if name == "" {
			name = "iPad"
		}
		return ModelSpec{Name: name, Width: 1640, Height: 2360, Scale: 2}
	}

	name := strings.TrimSpace(nameHint)
	if name == "" {
		name = pt
	}
	if name == "" {
		name = "iPhone"
	}
	return ModelSpec{Name: name, Width: 1170, Height: 2532, Scale: 3}
}

func compactAlphaNum(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
