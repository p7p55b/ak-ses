; Script Inno Setup - Installation utilisateur (SANS droits administrateur)
; Compiler avec Inno Setup Compiler (ISCC.exe installer\ak-ses-setup.iss)
; Prerequis: avoir compile bin\ak-ses-agent.exe au prealable

#define MyAppName "AK-SES Remote Support"
#define MyAppVersion "1.2.0"
#define MyAppPublisher "Studio Foxxo"
#define MyAppExeName "ak-ses-agent.exe"

[Setup]
AppId={{8E9B7D61-3C4A-4D2E-9F11-AKSESAGENT01}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
AppPublisher={#MyAppPublisher}
DefaultDirName={localappdata}\Programs\ak-ses
DefaultGroupName={#MyAppName}
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=dialog
OutputDir=..\bin\release
OutputBaseFilename=ak-ses-setup-user-v{#MyAppVersion}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
UninstallDisplayIcon={app}\{#MyAppExeName}

[Languages]
Name: "french"; MessagesFile: "compiler:Languages\French.isl"

[Tasks]
Name: "startup"; Description: "Lancer {#MyAppName} automatiquement au demarrage de Windows"; GroupDescription: "Options de demarrage:"

[Files]
Source: "..\bin\{#MyAppExeName}"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\{#MyAppName}"; Filename: "{app}\{#MyAppExeName}"
Name: "{autoprograms}\Desinstaller {#MyAppName}"; Filename: "{uninstallexe}"

[Registry]
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "AK-SES Remote Support"; ValueData: """{app}\{#MyAppExeName}"""; Flags: uninsdeletevalue; Tasks: startup

[Run]
Filename: "{app}\{#MyAppExeName}"; Description: "Lancer {#MyAppName}"; Flags: nowait postinstall skipifsilent
