import json, os, pathlib, subprocess, tempfile, unittest

BUILDER = pathlib.Path(__file__).resolve().parents[2] / 'scripts/build-image.sh'
MOCK = r'''#!/usr/bin/python3
import json,os,sys
from pathlib import Path
n=Path(sys.argv[0]).name;a=sys.argv[1:];root=Path(os.environ['MOCK_ROOT']);case=os.environ['MOCK_CASE']
with (root/'events').open('a') as f:f.write(json.dumps([n,*a])+'\n')
if n=='curl':
 p=Path(a[a.index('-o')+1]);p.write_bytes(b'mock');(root/'work').write_text(str(p.parent))
elif n=='sha256sum':
 if case=='bad_base':sys.exit(37)
elif n=='xz':Path(a[-1][:-3]).write_bytes(b'image')
elif n=='losetup' and '-f' in a:print('/dev/loop-test')
elif n=='partprobe' and case=='partprobe':sys.exit(37)
elif n=='parted':(root/'parted').touch()
elif n=='blockdev':
 if case=='fsck_retry' and (root/'vanish').exists():
  c=int((root/'blk-fails').read_text()) if (root/'blk-fails').exists() else 0;(root/'blk-fails').write_text(str(c+1))
  if c<2:sys.exit(1)
 elif case in ('fsck_device_lost','resize_never') and (root/'lost').exists():sys.exit(1)
 elif case=='baseline_lost':
  c=int((root/'blk-calls').read_text()) if (root/'blk-calls').exists() else 0;(root/'blk-calls').write_text(str(c+1))
  if c>=1:sys.exit(1)
 print(2048 if (root/'parted').exists() and case!='no_partition_growth' else 1024)
elif n=='e2fsck':
 if case=='fsck_device_lost':(root/'lost').touch();sys.exit(8)
 if case=='fsck_retry':
  c=int((root/'fsck-calls').read_text()) if (root/'fsck-calls').exists() else 0;(root/'fsck-calls').write_text(str(c+1))
  if c==0:(root/'vanish').touch();sys.exit(8)
 if case=='fsck_recreate':
  c=int((root/'fsck-calls').read_text()) if (root/'fsck-calls').exists() else 0;(root/'fsck-calls').write_text(str(c+1))
  if c==0:sys.exit(8)
 sys.exit(int(os.environ['FS_STATUS']))
elif n=='dumpe2fs':
 if case=='dumpe_never':sys.stderr.write('dumpe2fs: No such file or directory while trying to open\n');sys.exit(1)
 if case=='dumpe_corrupt':sys.stderr.write('dumpe2fs: Bad magic number in super-block while trying to open\n');sys.exit(1)
 if case=='dumpe_first_lost':
  c=int((root/'dumpe-calls').read_text()) if (root/'dumpe-calls').exists() else 0;(root/'dumpe-calls').write_text(str(c+1))
  if c==0:sys.stderr.write('dumpe2fs: No such file or directory while trying to open\n');sys.exit(1)
 if case=='resize_never':(root/'lost').touch()
 print('Block count: '+('invalid' if case=='invalid_fs' and (root/'resized').exists() else ('200' if (root/'resized').exists() and case!='no_fs_growth' else '100')))
elif n=='resize2fs':
 if case=='resize_retry':
  c=int((root/'rsz-calls').read_text()) if (root/'rsz-calls').exists() else 0;(root/'rsz-calls').write_text(str(c+1))
  if c==0:sys.exit(1)
 (root/'resized').touch()
elif n=='install' and case=='after_bootmount':sys.exit(37)
elif n=='umount' and case=='cleanup_failure':sys.exit(37)
elif n=='mount':
 target=Path(a[-1]);isroot=target.name=='root'
 if case=='mount_once_lost' and isroot and not (root/'mnt-once').exists():(root/'mnt-once').touch();sys.stderr.write('mount: mount system call failed: No such file or directory\n');sys.exit(37)
 if case=='mount_bad_fs' and isroot:sys.stderr.write('mount: wrong fs type, bad option, bad superblock on /dev/loop-testp2\n');sys.exit(32)
 if case=='mount_special_missing' and isroot and not (root/'mnt-special').exists():(root/'mnt-special').touch();sys.stderr.write('mount: special device /dev/loop-testp2 does not exist.\n');sys.exit(32)
 if case=='mount_no_point' and isroot:sys.stderr.write('mount: mount point does not exist.\n');sys.exit(32)
 if (case=='rootmount' and isroot) or (case=='bootmount' and not isroot):sys.exit(37)
 if isroot:
  for p in ['etc/systemd/system','usr/local/bin']: (target/p).mkdir(parents=True,exist_ok=True)
'''

class BuilderMocks(unittest.TestCase):
 def run_case(self,case='ok',fs=0):
  with tempfile.TemporaryDirectory() as t:
   root=pathlib.Path(t);bin=root/'bin';bin.mkdir();mock=bin/'mock';mock.write_text(MOCK);mock.chmod(0o755)
   for n in ['curl','sha256sum','xz','dd','losetup','partprobe','parted','blockdev','e2fsck','dumpe2fs','resize2fs','mount','umount','install','chown','sleep','udevadm','lsblk','dmesg']:(bin/n).symlink_to(mock)
   fake=root/'binary';fake.write_text('synthetic');env={'PATH':str(bin)+':/usr/bin:/bin','MOCK_ROOT':str(root),'MOCK_CASE':case,'FS_STATUS':str(fs),'TMPDIR':str(root)}
   r=subprocess.run(['bash',str(BUILDER),str(fake),'arm64',str(root/'out.img'),'v0.15.0'],env=env,capture_output=True,text=True)
   events=[json.loads(x) for x in (root/'events').read_text().splitlines()];work=pathlib.Path((root/'work').read_text());self.assertEqual(work.exists(),case=='cleanup_failure','unexpected work directory state')
   return r,events
 def test_cleanup_after_failures(self):
  for case in ['bad_base','partprobe','rootmount','bootmount','after_bootmount']:
   with self.subTest(case=case):
    r,e=self.run_case(case);self.assertEqual(r.returncode,37);names=[x[0] for x in e]
    self.assertEqual('losetup' in names,case!='bad_base')
    self.assertEqual(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e),case!='bad_base')
    um=[x[-1].split('/')[-1] for x in e if x[0]=='umount'];self.assertEqual(um,['boot','root'] if case=='after_bootmount' else (['root'] if case=='bootmount' else []))
 def test_filesystem_status(self):
  for code in [0,1,2,4,8]:
   with self.subTest(code=code):
    r,e=self.run_case(fs=code);self.assertEqual(r.returncode,0 if code in [0,1] else code)
    names=[x[0] for x in e];self.assertEqual('resize2fs' in names,code in [0,1])
    self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
    if code in [0,1]:self.assertEqual([x[-1].split('/')[-1] for x in e if x[0]=='umount'],['boot','root'])
 def test_cleanup_failure_blocks_success(self):
  r,e=self.run_case('cleanup_failure');self.assertEqual(r.returncode,1);self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
 def test_no_growth_fails_closed(self):
  for case in ['no_partition_growth','no_fs_growth']:
   with self.subTest(case=case):
    r,e=self.run_case(case);self.assertNotEqual(r.returncode,0);self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e));self.assertFalse(any(x[0]=='mount' for x in e))
 def test_invalid_filesystem_block_count_fails_closed(self):
  r,e=self.run_case('invalid_fs');self.assertNotEqual(r.returncode,0);self.assertFalse(any(x[0]=='mount' for x in e))
 def test_transient_device_vanish_retries(self):
  r,e=self.run_case('fsck_retry')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('e2fsck'),2)
  self.assertIn('operational error status 8',r.stderr)
  self.assertTrue(any(x[0]=='mount' for x in e))
 def test_transient_vanish_retried_when_node_returns(self):
  r,e=self.run_case('fsck_recreate')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('e2fsck'),2)
  self.assertIn('operational error status 8',r.stderr)
  self.assertTrue(any(x[0]=='mount' for x in e))
 def test_resize_retries_transient_failure(self):
  r,e=self.run_case('resize_retry')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('resize2fs'),2)
  self.assertIn('no distinct transient status',r.stderr)
  self.assertTrue(any(x[0]=='mount' for x in e))
 def test_persistent_device_vanish_fails_clearly(self):
  r,e=self.run_case('fsck_device_lost')
  self.assertEqual(r.returncode,1)
  self.assertIn('did not become available',r.stderr)
  self.assertIn('unavailable for e2fsck retry',r.stderr)
  self.assertFalse(any(x[0]=='mount' for x in e))
  self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
 def test_resize_wait_failure_is_explicit(self):
  r,e=self.run_case('resize_never')
  self.assertEqual(r.returncode,1)
  self.assertIn('unavailable for resize2fs retry',r.stderr)
  self.assertFalse(any(x[0]=='mount' for x in e))
  self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
 def test_dumpe2fs_read_retries_transient_failure(self):
  r,e=self.run_case('dumpe_first_lost')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('dumpe2fs'),3)
  self.assertTrue(any(x[0]=='mount' for x in e))
 def test_dumpe2fs_read_failure_is_explicit(self):
  r,e=self.run_case('dumpe_never')
  self.assertEqual(r.returncode,1)
  self.assertIn('could not read block count',r.stderr)
  self.assertFalse(any(x[0]=='mount' for x in e))
  self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
 def test_dumpe2fs_deterministic_failure_fails_fast(self):
  r,e=self.run_case('dumpe_corrupt')
  self.assertEqual(r.returncode,1)
  names=[x[0] for x in e]
  self.assertEqual(names.count('dumpe2fs'),1)
  self.assertIn('Bad magic number',r.stderr)
  self.assertFalse(any(x[0]=='mount' for x in e))
 def test_mount_retries_transient_failure(self):
  r,e=self.run_case('mount_once_lost')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('mount'),3)
  self.assertEqual([x[-1].split('/')[-1] for x in e if x[0]=='umount'],['boot','root'])
 def test_mount_deterministic_failure_fails_fast(self):
  r,e=self.run_case('mount_bad_fs')
  self.assertEqual(r.returncode,32)
  names=[x[0] for x in e]
  self.assertEqual(names.count('mount'),1)
  self.assertIn('bad superblock',r.stderr)
  self.assertFalse(any(x[0]=='umount' for x in e))
 def test_mount_special_device_vanish_retries(self):
  r,e=self.run_case('mount_special_missing')
  self.assertEqual(r.returncode,0,r.stderr)
  names=[x[0] for x in e]
  self.assertEqual(names.count('mount'),3)
  self.assertEqual([x[-1].split('/')[-1] for x in e if x[0]=='umount'],['boot','root'])
 def test_mount_point_missing_fails_fast(self):
  r,e=self.run_case('mount_no_point')
  self.assertEqual(r.returncode,32)
  names=[x[0] for x in e]
  self.assertEqual(names.count('mount'),1)
  self.assertIn('mount point does not exist',r.stderr)
  self.assertFalse(any(x[0]=='umount' for x in e))
 def test_baseline_size_read_fails_closed(self):
  r,e=self.run_case('baseline_lost')
  self.assertEqual(r.returncode,1)
  self.assertIn('could not read root partition size',r.stderr)
  self.assertFalse(any(x[0]=='mount' for x in e))
  self.assertFalse(any(x[0]=='parted' for x in e))
  self.assertTrue(any(x[0]=='losetup' and x[1:]==['-d','/dev/loop-test'] for x in e))
 def test_partition_growth_precedes_filesystem_resize(self):
  r,e=self.run_case();self.assertEqual(r.returncode,0);names=[x[0] for x in e]
  self.assertLess(names.index('parted'),names.index('e2fsck'));self.assertLess(names.index('e2fsck'),names.index('resize2fs'));self.assertLess(names.index('resize2fs'),names.index('mount'))
  self.assertEqual(sum(n=='partprobe' for n in names),2)
if __name__=='__main__':unittest.main(verbosity=2)
