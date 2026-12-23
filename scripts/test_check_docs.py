import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from check_docs import check


class DocsCheckTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        (self.root / "docs").mkdir()
        (self.root / "docs/guide.md").write_text(
            "# JWT 滚动轮换\n## 选项（`DB_DRIVER`）\n## 说明\n## 说明\n", encoding="utf-8"
        )
        (self.root / "main.go").write_text("package main\nfunc main() {}\n")
        (self.root / "docs/a b(1).png").touch()

    def scan(self, text):
        (self.root / "README.md").write_text(text, encoding="utf-8")
        files = {p.relative_to(self.root).as_posix() for p in self.root.rglob("*") if p.is_file()}
        return check(self.root, files)

    def test_local_targets(self):
        self.assertEqual([], self.scan(
            '# 目录\n[本页](#目录) [目录](docs/) [源码](main.go#L1-L2)\n'
            '[密钥](docs/guide.md#jwt-滚动轮换) [字段](docs/guide.md#选项db_driver)\n'
            '[重复](docs/guide.md#说明-1) [图](<docs/a b(1).png>)\n'
            '![图片](docs/a%20b(1).png "图例") [指南][Guide]\n[guide]: docs/guide.md\n'
        ))

    def test_broken_targets_report_location(self):
        for target, reason in [
            ("missing.md", "目标不存在"), ("docs/Guide.md", "大小写"),
            ("docs/guide.md#不存在", "锚点"), ("#不存在", "锚点"),
            ("main.go#L3", "行号"), ("main.go#L2-L1", "行号"),
            ("../outside.md", "仓库内"), ("%2e%2e/outside.md", "仓库内"),
        ]:
            with self.subTest(target=target):
                errors = self.scan(f"# 正文\n[引用]({target})")
                self.assertEqual(len(errors), 1)
                self.assertEqual(errors[0][:2], ("README.md", 2))
                self.assertIn(reason, errors[0][2])

    def test_reference_and_image(self):
        errors = self.scan("[文档][missing]\n![示例](missing.png)\n[other]: gone.md")
        self.assertEqual([1, 2, 3], [line for _, line, _ in errors])

    def test_examples_and_external_links(self):
        self.assertEqual([], self.scan(
            "`[示例](bad.md)` [网站](https://example.org/docs) [邮件](mailto:test@example.org)\n"
            "```md\n[示例](missing.md)\n```\n~~~\n[示例](missing.md)\n~~~\n"
        ))
        self.assertTrue(self.scan("```\n## 示例\n```\n[引用](#示例)"))

    def test_machine_paths_even_in_code(self):
        for path in ["file:///tmp/example", "/Users/example/project", "/home/user/repo", r"C:\Users\example", "~/repo"]:
            with self.subTest(path=path):
                self.assertTrue(self.scan(f"```\n{path}\n```"))

    def test_cli_checks_untracked_docs_but_not_ignored_files(self):
        subprocess.run(["git", "init", "-q"], cwd=self.root, check=True)
        scripts = self.root / "scripts"
        scripts.mkdir()
        script = scripts / "check_docs.py"
        shutil.copyfile(Path(__file__).with_name("check_docs.py"), script)
        (self.root / ".gitignore").write_text("ignored.md\n")
        (self.root / "ignored.md").write_text("[broken](missing.md)")
        readme = self.root / "README.md"
        readme.write_text("[guide](docs/guide.md)\n")
        cmd = [sys.executable, str(script)]
        result = subprocess.run(cmd, cwd=scripts, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        # README 已加入 Git，目标仅在本地存在：干净检出会断链。
        subprocess.run(["git", "add", "README.md"], cwd=self.root, check=True)
        result = subprocess.run(cmd, cwd=scripts, capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn("README.md:1:", result.stderr)
        self.assertIn("未跟踪文件", result.stderr)
        subprocess.run(["git", "add", "docs/guide.md"], cwd=self.root, check=True)
        result = subprocess.run(cmd, cwd=scripts, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        readme.write_text("[guide](docs/guide.md)\n[missing](ignored.md)\n")
        result = subprocess.run(cmd, cwd=scripts, capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn("README.md:2:", result.stderr)


if __name__ == "__main__":
    unittest.main()
