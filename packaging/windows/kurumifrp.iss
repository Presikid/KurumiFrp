#ifndef AppVersion
  #error AppVersion is required
#endif
#ifndef PayloadDir
  #error PayloadDir is required
#endif
#ifndef OutputPath
  #error OutputPath is required
#endif

[Setup]
; 支持矩阵：Windows 10（x64 / arm64）、Windows 11、Windows Server 2016 及以上。
; 二进制由 Go 1.23 构建，Go 官方运行时自 1.21 起已不再支持 Windows 7 SP1 / 8.1，
; 因此 MinVersion 必须为 10.0（原 6.1sp1 会让安装程序在 Win7 上放行、随后进程直接起不来）；
; 如需进一步收紧到 Windows Server 2019，可改为 10.0.17763。
AppId=io.github.Presikid.KurumiFRP
AppName=KurumiFRP
AppVersion={#AppVersion}
AppPublisher=Presikid
AppPublisherURL=https://github.com/Presikid/KurumiFrp
DefaultDirName={commonpf}\KurumiFRP
UsePreviousAppDir=yes
DisableDirPage=no
DisableProgramGroupPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible or arm64
ArchitecturesInstallIn64BitMode=x64compatible or arm64
MinVersion=10.0
WizardStyle=modern
WizardImageFile=wizard.bmp
WizardSmallImageFile=wizard-small.bmp
SetupIconFile=kurumi.ico
UninstallDisplayName=KurumiFRP
UninstallDisplayIcon={app}\kurumi.ico
OutputDir={#OutputPath}
OutputBaseFilename=KurumiFRP-{#AppVersion}-Setup
Compression=lzma2
SolidCompression=yes

[Languages]
Name: "chinesesimplified"; MessagesFile: "ChineseSimplified.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[CustomMessages]
chinesesimplified.DesktopTask=创建桌面快捷方式（双击在浏览器打开 WebUI）
english.DesktopTask=Create a desktop shortcut (opens WebUI in browser)
chinesesimplified.AutostartTask=开机自动在后台静默启动 KurumiFRP 服务
english.AutostartTask=Start KurumiFRP background service silently at sign-in
chinesesimplified.AskCleanPurge=是否同时执行「清洁卸载」，彻底删除软件安装目录内的所有配置文件 (data) 与运行数据？
english.AskCleanPurge=Perform a Clean Uninstall and remove all configuration files (data) inside the installation folder?

[Tasks]
Name: desktopicon; Description: "{cm:DesktopTask}"
Name: autostart; Description: "{cm:AutostartTask}"; Flags: unchecked

[Dirs]
Name: "{app}\data"; Permissions: users-modify
Name: "{app}\data\configs"; Permissions: users-modify
Name: "{app}\data\runtime"; Permissions: users-modify

[Files]
Source: "{#PayloadDir}\amd64\kurumi.exe"; DestDir: "{app}"; Flags: ignoreversion; Check: not IsArm64
Source: "{#PayloadDir}\amd64\bundled\*"; DestDir: "{app}\bundled"; Flags: ignoreversion recursesubdirs createallsubdirs; Check: not IsArm64
Source: "{#PayloadDir}\arm64\kurumi.exe"; DestDir: "{app}"; Flags: ignoreversion; Check: IsArm64
Source: "{#PayloadDir}\arm64\bundled\*"; DestDir: "{app}\bundled"; Flags: ignoreversion recursesubdirs createallsubdirs; Check: IsArm64
Source: "{#PayloadDir}\README.md"; DestDir: "{app}"; Flags: ignoreversion
Source: "kurumi.ico"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{group}\KurumiFRP WebUI"; Filename: "{app}\kurumi.exe"; Parameters: "--open"; WorkingDir: "{app}"; IconFilename: "{app}\kurumi.ico"
Name: "{group}\卸载 KurumiFRP"; Filename: "{uninstallexe}"
Name: "{commondesktop}\KurumiFRP"; Filename: "{app}\kurumi.exe"; Parameters: "--open"; WorkingDir: "{app}"; IconFilename: "{app}\kurumi.ico"; Tasks: desktopicon
Name: "{commonstartup}\KurumiFRP"; Filename: "{app}\kurumi.exe"; Parameters: "--headless"; WorkingDir: "{app}"; Tasks: autostart

[Run]
Filename: "{app}\kurumi.exe"; Parameters: "--native-maintenance init --install-dir ""{app}"""; Flags: runhidden waituntilterminated
Filename: "{app}\kurumi.exe"; Parameters: "--open"; Description: "启动 KurumiFRP 并在浏览器打开时崎狂三 WebUI"; Flags: nowait postinstall skipifsilent runasoriginaluser
Filename: "{app}\kurumi.exe"; Parameters: "--headless --listen ""{param:LISTENADDR|auto}"" {code:DataArgs}"; WorkingDir: "{app}"; Flags: nowait runhidden runasoriginaluser; Check: ShouldRestartHeadless

[Code]
function ShouldRestartHeadless: Boolean;
begin
  Result := ExpandConstant('{param:RESTARTDAEMON|0}') = '1';
end;

function DataArgs(Param: String): String;
var
  DataDir: String;
begin
  DataDir := Trim(ExpandConstant('{param:DATADIR|}'));
  if DataDir = '' then
    Result := ''
  else
    Result := '--data "' + AddBackslash(DataDir) + '."';
end;

function WaitForExecutable(const ExePath: String): Boolean;
var
  I: Integer;
  Stream: TFileStream;
begin
  Result := True;
  for I := 1 to 60 do begin
    if not FileExists(ExePath) then
      Exit;
    try
      Stream := TFileStream.Create(ExePath, fmOpenReadWrite or fmShareDenyNone);
      Stream.Free;
      Exit;
    except
      Sleep(250);
    end;
  end;
  Result := False;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  ResultCode: Integer;
  ExePath, StopParams: String;
begin
  Result := '';
  ExePath := ExpandConstant('{app}\kurumi.exe');
  if FileExists(ExePath) then begin
    StopParams := '--stop';
    if DataArgs('') <> '' then
      StopParams := StopParams + ' ' + DataArgs('');
    ExecAsOriginalUser(ExePath, StopParams, ExpandConstant('{app}'), SW_HIDE, ewWaitUntilTerminated, ResultCode);
    if not WaitForExecutable(ExePath) then
      Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM kurumi.exe', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
  end;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  ResultCode: Integer;
  AppDir, ExePath, FallbackDataDir: String;
begin
  AppDir := ExpandConstant('{app}');
  ExePath := AppDir + '\kurumi.exe';
  if CurUninstallStep = usUninstall then begin
    if FileExists(ExePath) then
      Exec(ExePath, '--stop', AppDir, SW_HIDE, ewWaitUntilTerminated, ResultCode);
    Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM kurumi.exe', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
  end else if CurUninstallStep = usPostUninstall then begin
    if (not UninstallSilent) and (MsgBox(ExpandConstant('{cm:AskCleanPurge}'), mbConfirmation, MB_YESNO) = IDYES) then begin
      DelTree(AppDir + '\data', True, True, True);
      DelTree(AppDir + '\runtime', True, True, True);
      FallbackDataDir := ExpandConstant('{localappdata}\KurumiFRP');
      if DirExists(FallbackDataDir) then
        DelTree(FallbackDataDir, True, True, True);
      DeleteFile(AppDir + '\native-install.json');
      RemoveDir(AppDir);
    end;
  end;
end;
