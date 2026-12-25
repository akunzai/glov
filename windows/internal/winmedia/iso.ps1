# Writes the folder GLOV_ISO_SOURCE as a UDF image, GLOV_ISO_OUT, labelled GLOV_ISO_LABEL, that boots GLOV_ISO_BOOT under
# UEFI if that is set. IMAPI2FS needs no elevation. Paths come in the environment, so nothing in them is read as code.
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Runtime.InteropServices;
using System.Runtime.InteropServices.ComTypes;
public static class GlovISO {
    [DllImport("shlwapi.dll", CharSet = CharSet.Unicode, PreserveSig = false)]
    static extern void SHCreateStreamOnFileEx(string file, uint mode, uint attributes, bool create, IntPtr template, out IStream stream);
    public static object Open(string path) {
        IStream s;
        SHCreateStreamOnFileEx(path, 0x20, 0, false, IntPtr.Zero, out s); // STGM_READ | STGM_SHARE_DENY_WRITE
        return s;
    }
    public static void Save(object stream, string path) {
        var s = (IStream)stream;
        var b = new byte[1 << 20];
        IntPtr n = Marshal.AllocHGlobal(4);
        try {
            using (var f = File.Create(path)) {
                for (;;) {
                    s.Read(b, b.Length, n);
                    int got = Marshal.ReadInt32(n);
                    if (got == 0) break;
                    f.Write(b, 0, got);
                }
            }
        } finally { Marshal.FreeHGlobal(n); }
    }
}
'@
$fs = New-Object -ComObject IMAPI2FS.MsftFileSystemImage
$fs.FileSystemsToCreate = 4 # UDF: an image file may pass 4 GiB
$fs.UDFRevision = 0x102
$fs.FreeMediaBlocks = 0 # no size limit
$fs.VolumeName = $env:GLOV_ISO_LABEL
if ($env:GLOV_ISO_BOOT) {
    $boot = New-Object -ComObject IMAPI2FS.BootOptions
    $boot.AssignBootImage([GlovISO]::Open($env:GLOV_ISO_BOOT))
    $boot.PlatformId = 0xEF # EFI
    $boot.Emulation = 0
    $fs.BootImageOptions = $boot
}
$fs.Root.AddTree($env:GLOV_ISO_SOURCE, $false)
[GlovISO]::Save($fs.CreateResultImage().ImageStream, $env:GLOV_ISO_OUT)
