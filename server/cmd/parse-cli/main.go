// Command parse-cli 单机解析 PDF/图片为 markdown + 结构化 JSON。
// 用于目标机联调（真实模型）与本地全链路验证（mock 后端）。
//
// 示例：
//
//	parse-cli -input doc.pdf -out outdir                    # mock（默认）
//	parse-cli -input page.png -backend mock                 # 结果打印到 stdout
//	parse-cli -input doc.pdf -backend yzma \
//	  -model /models/MinerU2.5-Pro-2604-1.2B.Q8_0.gguf \
//	  -mmproj /models/MinerU2.5-Pro-2604-1.2B.mmproj-Q8_0.gguf
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"mineru/server/internal/adapters"
	"mineru/server/internal/config"
	"mineru/server/internal/infer"
	"mineru/server/internal/jobs"
	"mineru/server/internal/pdf"
	"mineru/server/internal/pipeline"
	"mineru/server/internal/result"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "parse-cli: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("parse-cli", flag.ContinueOnError)
	fs.SetOutput(stdout)
	configPath := fs.String("config", "", "YAML 配置文件路径")
	input := fs.String("input", "", "输入文件路径（PDF/PNG/JPEG/GIF/WEBP）")
	outDir := fs.String("out", "", "输出目录（result.json + 每页 .md + full.md）；留空打印到 stdout")
	backend := fs.String("backend", "", "覆盖配置 model.backend（mock|yzma）")
	model := fs.String("model", "", "覆盖配置 model.path")
	mmproj := fs.String("mmproj", "", "覆盖配置 model.mmproj")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *input == "" {
		return errors.New("-input is required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *backend != "" {
		cfg.Model.Backend = *backend
	}
	if *model != "" {
		cfg.Model.Path = *model
	}
	if *mmproj != "" {
		cfg.Model.MMProj = *mmproj
	}

	data, err := os.ReadFile(*input)
	if err != nil {
		return err
	}

	be, err := infer.New(cfg.Model.Backend, adapters.InferOptions(cfg))
	if err != nil {
		return err
	}
	defer be.Close()

	// PDF 才需要渲染器（WASM 池初始化较慢，图片输入跳过）
	var renderer pipeline.Renderer
	if bytes.HasPrefix(data, []byte("%PDF")) {
		r, err := pdf.NewRenderer(adapters.PDFOptions(cfg))
		if err != nil {
			return err
		}
		defer r.Close()
		renderer = adapters.PDFRenderer{R: r}
	}

	jm := jobs.NewManager()
	svc := pipeline.New(adapters.PipelineDeps(cfg, renderer, be, jm))
	job := jm.Create(filepath.Base(*input))

	start := time.Now()
	_ = svc.Run(job.ID, job.Filename, data)

	j, ok := jm.Get(job.ID)
	if !ok {
		return errors.New("task vanished")
	}
	if j.Status != jobs.StatusSucceeded || j.Result == nil {
		if j.Err != nil {
			return fmt.Errorf("task %s: %s", j.Status, j.Err.Error())
		}
		return fmt.Errorf("task %s", j.Status)
	}

	if *outDir != "" {
		if err := writeOutputs(*outDir, j.Result); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "outputs written to %s\n", *outDir)
	} else {
		fmt.Fprintln(stdout, j.Result.FullMarkdown)
	}
	fmt.Fprintf(stdout, "task %s succeeded: %d page(s) in %v\n",
		j.ID, j.Result.Meta.Pages, time.Since(start).Round(time.Millisecond))
	return nil
}

func writeOutputs(dir string, doc *result.Document) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "result.json"), data, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "full.md"), []byte(doc.FullMarkdown), 0o644); err != nil {
		return err
	}
	for _, p := range doc.Pages {
		name := fmt.Sprintf("page_%03d.md", p.Index)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(p.Markdown), 0o644); err != nil {
			return err
		}
	}
	if len(doc.Images) > 0 {
		imgDir := filepath.Join(dir, "images")
		if err := os.MkdirAll(imgDir, 0o755); err != nil {
			return err
		}
		for _, img := range doc.Images {
			path := filepath.Join(imgDir, img.Name)
			if err := os.WriteFile(path, img.Data, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}
