(function(){
  var t = localStorage.getItem('theme') || 'dark';
  document.documentElement.setAttribute('data-theme', t);
})();
function toggleTheme(){
  var t = document.documentElement.getAttribute('data-theme') === 'dark' ? 'light' : 'dark';
  document.documentElement.setAttribute('data-theme', t);
  localStorage.setItem('theme', t);
  updateThemeControls(t);
}
function updateThemeControls(t){
  document.querySelectorAll('.theme-btn').forEach(function(b){
    b.setAttribute('aria-pressed', t === 'light' ? 'true' : 'false');
  });
}
document.addEventListener('DOMContentLoaded', function(){
  updateThemeControls(document.documentElement.getAttribute('data-theme'));
});
