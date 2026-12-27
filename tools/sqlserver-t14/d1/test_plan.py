"""D-1の公開手順からパターンを読み、Macで静的検査と合成出力の対照を実施。"""
from pathlib import Path
import re
import unittest

DOC = Path(__file__).resolve().parents[3] / "docs/sqlserver/stage04-t14-d1.md"
NORMAL, ADMIN = re.findall(r'```powershell\n(.*?)\n```', DOC.read_text(), re.S)
PORTS = re.findall(r"\[string\]\$line -match '([^']+)'", NORMAL)
SECTOR, = re.findall(r"\[string\]\$line -match '([^']+)'", ADMIN)


def fields(text, patterns):
    found = {}
    for line in text.splitlines():
        for i, pattern in enumerate(patterns):
            match = re.fullmatch(pattern, line, re.I)
            if match:
                key = i if len(patterns) > 1 else match[1]
                if key in found:
                    return {}
                found[key] = int(match[2])
    return found


def port(text):
    result = fields(text, PORTS)
    if len(result) != 2:
        return None
    lo, count = result[0], result[1]
    hi = lo + count - 1
    return lo <= 14330 <= hi if lo >= 1 and count >= 1 and hi <= 65535 else None


class Plan(unittest.TestCase):
    def test_scopes(self):
        for block in (NORMAL, ADMIN):
            self.assertTrue(block.startswith("& {") and block.endswith("}"))
            self.assertNotRegex(block, r"(?i)\b(Set-|Start-|Stop-|Restart-|Remove-|Add-|Install-|Enable-|Invoke-|Out-File|Win32_Product|SetValue|Bypass|Format-List|Write-Error)")
            self.assertNotRegex(block, r'(?im)^\s*\$(?:raw|entry|key|names|connections|env:username|env:computername)\s*$')
        self.assertNotIn("fsutil.exe", NORMAL)
        self.assertIn("fsutil.exe fsinfo sectorinfo", ADMIN)
        self.assertIn("OpenSubKey($path,$false)", NORMAL)
        for state in ("not-registered", "not-on-path", "denied", "unknown", "ok:"):
            self.assertIn(state, NORMAL)
        for item in ("-ge 461808", "Registry32", "Registry64", "14330", "Get-NetTCPConnection"):
            self.assertIn(item, NORMAL)

    def test_ranges(self):
        for sample, expected in [
            ("Start Port: 49152\nNumber of Ports: 16384", False),
            ("開始ポート : 14330\nポート数 : 1", True),
            ("ポートの数：2\n開始ポート番号：14329", True),
            ("Start Port: 14331\nNumber of Ports: 1", False),
            ("Start Port: 65535\nNumber of Ports: 2", None),
            ("Start Port: 14330\nNumber of Ports: 0", None),
            ("Start Port: 14330\nNumber of Ports: 1\nStart Port: 14331", None),
            ("Access denied", None), ("Start Port: 14330", None),
            ("Computer: 14330\nPrivate: 1", None),
        ]:
            with self.subTest(sample=sample):
                self.assertIs(port(sample), expected)

    def test_sanitized_inventory(self):
        # Exercise the selection expressions that appear in the PowerShell block.
        odbc = re.search(r"\$_ -match '([^']+)' -and \$k.GetValue", NORMAL)[1]
        services = re.search(r"\$_.Name -match '(\^\([^']+)'", NORMAL)[1]
        names = ["ODBC Driver 18 for SQL Server", "SQL Server", "SYNTHETIC-PRIVATE-NAME"]
        selected = [name for name in names if re.search(odbc, name, re.I)]
        summary = f"ok:{len(selected)},v17={any('17' in n for n in selected)},v18={any('18' in n for n in selected)}"
        self.assertEqual(summary, "ok:2,v17=False,v18=True")
        self.assertEqual(sum(bool(re.search(services,n,re.I)) for n in ["MSSQL$DEMO","SQLBrowser","SYNTHETIC-PRIVATE-NAME"]),2)
        deny = re.search(r"\(\$raw -join ' '\) -match '([^']+)'", NORMAL)[1]
        self.assertIsNotNone(re.search(deny,"アクセスが拒否されました"))
        self.assertIsNone(re.search(deny,"unexpected locale"))
        self.assertIn("$e.StatusCode -eq 'AccessDenied'",NORMAL)
        self.assertIn('return \'not-registered\'',NORMAL)
        self.assertIn('"ok:$n"',NORMAL)

    def test_sector(self):
        keys = ["LogicalBytesPerSector","PhysicalBytesPerSectorForAtomicity",
                "PhysicalBytesPerSectorForPerformance","FileSystemEffectivePhysicalBytesPerSectorForAtomicity"]
        for a,b,ok in [(512,512,True),(4096,4096,True),(512,4096,True),(16384,4096,False),(4096,8192,False)]:
            lines = [f"{k} : {v}" for k,v in zip(keys,[512,a,b,4096])]
            result = fields("\n".join(lines),[SECTOR])
            self.assertEqual(len(result),4)
            self.assertEqual(all(result[k] in (512,4096) for k in keys[1:3]),ok)
            self.assertNotEqual(len(fields("\n".join(lines[:-1]),[SECTOR])),4)
            self.assertNotEqual(len(fields("\n".join(lines+[lines[0]]),[SECTOR])),4)


if __name__ == "__main__":
    unittest.main(verbosity=2)
