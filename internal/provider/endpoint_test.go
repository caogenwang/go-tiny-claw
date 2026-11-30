package provider

import "testing"

// 端点解析决定「这次运行打给谁、带不带凭证」，配错会把空 key 发到远程服务上。
func TestResolveEndpoint(t *testing.T) {
	cases := map[string]struct {
		env     map[string]string
		args    [3]string // baseURL, model, apiKey（显式参数，优先级最高）
		wantErr bool
		baseURL string
		model   string
	}{
		"本地端点免凭证": {
			env:     map[string]string{"CLAW_BASE_URL": "http://localhost:1234/v1", "CLAW_MODEL": "local-model"},
			baseURL: "http://localhost:1234/v1",
			model:   "local-model",
		},
		"远程端点缺凭证直接报错": {
			env:     map[string]string{},
			wantErr: true,
		},
		"显式参数覆盖环境变量": {
			env:     map[string]string{"CLAW_BASE_URL": DefaultZhipuBaseURL},
			args:    [3]string{"http://localhost:1234/v1", "flag-model", ""},
			baseURL: "http://localhost:1234/v1",
			model:   "flag-model",
		},
		"智谱凭证可回落": {
			env:     map[string]string{"ZHIPU_API_KEY": "test-key"},
			baseURL: DefaultZhipuBaseURL,
			model:   DefaultModel,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, key := range []string{"CLAW_BASE_URL", "CLAW_MODEL", "CLAW_API_KEY", "ZHIPU_API_KEY"} {
				t.Setenv(key, "")
			}
			for key, value := range tc.env {
				t.Setenv(key, value)
			}

			ep, err := ResolveEndpoint(tc.args[0], tc.args[1], tc.args[2])
			if tc.wantErr {
				if err == nil {
					t.Fatal("远程端点缺凭证时必须报错")
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if ep.BaseURL != tc.baseURL {
				t.Fatalf("BaseURL 为 %q，期望 %q", ep.BaseURL, tc.baseURL)
			}
			if ep.Model != tc.model {
				t.Fatalf("Model 为 %q，期望 %q", ep.Model, tc.model)
			}
		})
	}
}
