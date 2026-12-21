case $- in *i*) ;; *) return 0 ;; esac

__osc7_cwd() {
	local s=$? p=$PWD out= i c n hex LC_ALL=C
	if [[ $p =~ ^[a-zA-Z0-9/._~-]+$ ]]; then
		out=$p
	else
		for ((i = 0; i < ${#p}; i++)); do
			c=${p:i:1}
			case $c in
				[a-zA-Z0-9/._~-]) out+=$c ;;
				*) printf -v n '%d' "'$c"; printf -v hex '%%%02X' "$((n & 0xFF))"; out+=$hex ;;
			esac
		done
	fi
	printf '\033]7;file://%s%s\033\\' "$HOSTNAME" "$out"
	return "$s"
}

if (( BASH_VERSINFO[0] > 5 || (BASH_VERSINFO[0] == 5 && BASH_VERSINFO[1] >= 1) )) && [[ ${PROMPT_COMMAND@a} == *a* ]]; then
	__osc7_found=0
	for __osc7_fn in "${PROMPT_COMMAND[@]}"; do
		[[ $__osc7_fn == __osc7_cwd ]] && __osc7_found=1 && break
	done
	(( __osc7_found )) || PROMPT_COMMAND=(__osc7_cwd "${PROMPT_COMMAND[@]}")
	unset __osc7_found __osc7_fn
else
	case ";${PROMPT_COMMAND:-};" in
		*';__osc7_cwd;'*) ;;
		*) PROMPT_COMMAND="__osc7_cwd${PROMPT_COMMAND:+;$PROMPT_COMMAND}" ;;
	esac
fi
