if (-not $global:__osc7_installed) {
	$global:__osc7_installed = $true
	$prev = (Get-Command prompt -ErrorAction SilentlyContinue).ScriptBlock
	if (-not $prev) {
		$prev = { "PS $($executionContext.SessionState.Path.CurrentLocation)$('>' * ($nestedPromptLevel + 1)) " }
	}
	$function:global:prompt = {
		$p = & $prev
		$loc = $executionContext.SessionState.Path.CurrentLocation
		if ($loc.Provider.Name -eq 'FileSystem') {
			$raw = $loc.ProviderPath
			if ($raw -match '^[A-Za-z]:\\') {
				$segs = $raw.Substring(3).Split([char[]]'\', [StringSplitOptions]::RemoveEmptyEntries) |
					ForEach-Object { [Uri]::EscapeDataString($_) }
				$esc = [char]27
				[Console]::Write("$esc]7;file:///$($raw.Substring(0,2))/$($segs -join '/')$esc\")
			}
		}
		$p
	}.GetNewClosure()
}
